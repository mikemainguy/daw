// C shim over Tracktion Engine. See include/engine_c_api.h for the threading contract.
//
// Real-time rule (pri-0f6tvp1): nothing in this file runs on the audio thread except
// what Tracktion itself does. The audio thread writes master levels into a
// LevelMeasurer::Client (Tracktion's own lock-free-ish spin-locked hand-off); the
// rest of what Go polls is atomics refreshed by a message-thread timer.

#include <juce_core/juce_core.h>
#include <juce_events/juce_events.h>
#include <juce_audio_formats/juce_audio_formats.h>
#include <tracktion_engine/tracktion_engine.h>

#include "engine_c_api.h"

#include <atomic>
#include <map>
#include <mutex>
#include <string>

namespace te = tracktion;

// Defined in juce_events (mac). JUCEApplication normally calls it; as an embedded
// library we must, or NSApp is nil and [NSApp run] returns immediately.
namespace juce { void initialiseNSApplication(); }

namespace
{
struct ClipRecord
{
    juce::File file;
    engine_clip_info_t info {};
};

// Device/transport facts refreshed on the message thread, read lock-free by Go.
struct PolledState
{
    std::atomic<double> sampleRate { 0 };
    std::atomic<int> bufferSize { 0 }, outLatency { 0 }, inLatency { 0 }, xruns { 0 };
};
} // namespace

struct engine : private juce::Timer
{
    engine()
    {
        tracktionEngine = std::make_unique<te::Engine> ("audio-daw");
        formats.registerBasicFormats();
        startTimerHz (20);
    }

    ~engine() override
    {
        stopTimer();
        {
            std::lock_guard lock (editMutex);
            detachMeters();
            edit.reset();
        }
        tracktionEngine.reset();
    }

    // ---- message thread only -------------------------------------------------
    void attachMeters()
    {
        auto* ctx = edit != nullptr ? edit->getCurrentPlaybackContext() : nullptr;

        if (ctx == meteredContext)
            return;

        detachMeters();

        if (ctx != nullptr)
        {
            ctx->masterLevels.addClient (masterClient);
            meteredContext = ctx;
        }
    }

    void detachMeters()
    {
        if (meteredContext != nullptr)
            meteredContext->masterLevels.removeClient (masterClient);

        meteredContext = nullptr;
        masterClient.reset();
    }

    void timerCallback() override
    {
        // Tracktion stops transports when it rebuilds devices (e.g. its first MIDI
        // scan after startup). The user's intent lives here, so resync to it.
        if (edit != nullptr && wantPlaying.load())
        {
            auto& transport = edit->getTransport();

            if (! transport.isPlaying())
            {
                if (transport.looping || transport.getPosition() < te::TimePosition() + edit->getLength())
                    transport.play (false);
                else
                    wantPlaying = false;   // ran off the end with looping off: a real stop
            }
        }

        // Re-validate the playback context (Tracktion can rebuild it on device changes).
        if (edit != nullptr && edit->getCurrentPlaybackContext() != meteredContext)
        {
            std::lock_guard lock (editMutex);
            attachMeters();
        }

        auto& dm = tracktionEngine->getDeviceManager().deviceManager;

        if (auto* dev = dm.getCurrentAudioDevice())
        {
            polled.sampleRate = dev->getCurrentSampleRate();
            polled.bufferSize = dev->getCurrentBufferSizeSamples();
            polled.outLatency = dev->getOutputLatencyInSamples();
            polled.inLatency = dev->getInputLatencyInSamples();
            polled.xruns = dev->getXRunCount();
        }
    }

    // --------------------------------------------------------------------------
    std::unique_ptr<te::Engine> tracktionEngine;
    std::unique_ptr<te::Edit> edit;

    // Guards edit/meteredContext swaps against the Go poller. The poller only
    // try_locks, so it can never stall the message thread (and never the audio thread).
    std::mutex editMutex;
    te::EditPlaybackContext* meteredContext = nullptr;
    te::LevelMeasurer::Client masterClient;
    PolledState polled;
    std::atomic<bool> wantPlaying { false };

    juce::AudioFormatManager formats;
    std::mutex clipsMutex;
    std::map<int32_t, ClipRecord> clips;
    int32_t nextClipId = 1;

    std::mutex errorMutex;
    std::string lastError;

    void setError (std::string e)
    {
        std::lock_guard lock (errorMutex);
        lastError = std::move (e);
    }
};

namespace
{
// Run fn on the JUCE message thread and wait. Exceptions never cross the C ABI.
template <typename Fn>
int onMessageThread (engine* e, Fn&& fn)
{
    if (e == nullptr)
        return ENGINE_ERR_BAD_ARG;

    auto result = juce::MessageManager::callSync ([&]() -> int
    {
        try
        {
            return fn();
        }
        catch (const std::exception& ex)
        {
            e->setError (ex.what());
            return ENGINE_ERR;
        }
        catch (...)
        {
            e->setError ("unknown C++ exception");
            return ENGINE_ERR;
        }
    });

    if (! result.has_value())
    {
        e->setError ("message thread not running");
        return ENGINE_ERR;
    }

    return *result;
}
} // namespace

extern "C" {

engine_t* engine_create (void)
{
    try
    {
        juce::initialiseNSApplication();
        juce::initialiseJuce_GUI();   // makes the calling (main) thread JUCE's message thread
        return new engine();
    }
    catch (...)
    {
        return nullptr;
    }
}

void engine_destroy (engine_t* e)
{
    delete e;
    juce::shutdownJuce_GUI();
}

void engine_run_loop (void)
{
    juce::MessageManager::getInstance()->runDispatchLoop();
}

void engine_quit_loop (void)
{
    if (auto* mm = juce::MessageManager::getInstanceWithoutCreating())
        mm->stopDispatchLoop();
}

const char* engine_last_error (engine_t* e)
{
    if (e == nullptr)
        return "null engine";

    std::lock_guard lock (e->errorMutex);
    return e->lastError.c_str();
}

int engine_load_file (engine_t* e, const char* path, engine_clip_info_t* out)
{
    if (path == nullptr || out == nullptr)
        return ENGINE_ERR_BAD_ARG;

    const juce::File file (juce::String::fromUTF8 (path));

    return onMessageThread (e, [&]() -> int
    {
        if (! file.existsAsFile())
        {
            e->setError ("no such file: " + file.getFullPathName().toStdString());
            return ENGINE_ERR;
        }

        te::AudioFile audioFile (*e->tracktionEngine, file);

        if (! audioFile.isValid())
        {
            e->setError ("unsupported audio file: " + file.getFullPathName().toStdString());
            return ENGINE_ERR;
        }

        auto newEdit = te::createEmptyEdit (*e->tracktionEngine, juce::File());
        newEdit->ensureNumberOfAudioTracks (1);
        auto* track = te::getAudioTracks (*newEdit)[0];
        const auto length = te::TimeDuration::fromSeconds (audioFile.getLength());

        auto clip = track->insertWaveClip (file.getFileNameWithoutExtension(), file,
                                           { { {}, length }, {} }, false);
        if (clip == nullptr)
        {
            e->setError ("could not insert clip");
            return ENGINE_ERR;
        }

        auto& transport = newEdit->getTransport();
        transport.setLoopRange (clip->getEditTimeRange());
        transport.looping = true;
        transport.setPosition (te::TimePosition());

        {
            std::lock_guard lock (e->editMutex);
            e->detachMeters();

            if (e->edit != nullptr)
                e->edit->getTransport().stop (false, true);

            e->wantPlaying = false;
            e->edit = std::move (newEdit);
            e->edit->getTransport().ensureContextAllocated();
            e->attachMeters();
        }

        engine_clip_info_t info {};
        info.length_sec = audioFile.getLength();
        info.sample_rate = audioFile.getSampleRate();
        info.num_channels = audioFile.getNumChannels();
        info.num_frames = audioFile.getLengthInSamples();

        std::lock_guard lock (e->clipsMutex);
        info.clip_id = e->nextClipId++;
        e->clips[info.clip_id] = { file, info };
        *out = info;
        return ENGINE_OK;
    });
}

int engine_play (engine_t* e)
{
    return onMessageThread (e, [&]() -> int
    {
        if (e->edit == nullptr) return ENGINE_ERR_NO_EDIT;
        e->wantPlaying = true;
        e->edit->getTransport().play (false);
        return ENGINE_OK;
    });
}

int engine_stop (engine_t* e)
{
    return onMessageThread (e, [&]() -> int
    {
        if (e->edit == nullptr) return ENGINE_ERR_NO_EDIT;
        e->wantPlaying = false;
        e->edit->getTransport().stop (false, false);
        return ENGINE_OK;
    });
}

int engine_set_position (engine_t* e, double seconds)
{
    return onMessageThread (e, [&]() -> int
    {
        if (e->edit == nullptr) return ENGINE_ERR_NO_EDIT;
        e->edit->getTransport().setPosition (te::TimePosition::fromSeconds (std::max (0.0, seconds)));
        return ENGINE_OK;
    });
}

int engine_set_looping (engine_t* e, int32_t looping)
{
    return onMessageThread (e, [&]() -> int
    {
        if (e->edit == nullptr) return ENGINE_ERR_NO_EDIT;
        e->edit->getTransport().looping = looping != 0;
        return ENGINE_OK;
    });
}

int engine_set_master_gain_db (engine_t* e, float db)
{
    return onMessageThread (e, [&]() -> int
    {
        if (e->edit == nullptr) return ENGINE_ERR_NO_EDIT;
        if (auto vol = e->edit->getMasterVolumePlugin())
            vol->setVolumeDb (juce::jlimit (-100.0f, 6.0f, db));
        return ENGINE_OK;
    });
}

int engine_configure_device (engine_t* e, int32_t buffer_size, double sample_rate)
{
    return onMessageThread (e, [&]() -> int
    {
        auto& dm = e->tracktionEngine->getDeviceManager().deviceManager;
        auto setup = dm.getAudioDeviceSetup();

        if (buffer_size > 0)  setup.bufferSize = buffer_size;
        if (sample_rate > 0)  setup.sampleRate = sample_rate;

        auto err = dm.setAudioDeviceSetup (setup, true);

        if (err.isNotEmpty())
        {
            e->setError (err.toStdString());
            return ENGINE_ERR;
        }

        return ENGINE_OK;
    });
}

int engine_device_name (engine_t* e, char* out, int32_t out_len)
{
    if (out == nullptr || out_len <= 0)
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        juce::String name ("(no device)");

        if (auto* dev = e->tracktionEngine->getDeviceManager().deviceManager.getCurrentAudioDevice())
            name = dev->getTypeName() + ": " + dev->getName();

        name.copyToUTF8 (out, (size_t) out_len);
        return ENGINE_OK;
    });
}

int engine_get_meters (engine_t* e, engine_meters_t* out)
{
    if (e == nullptr || out == nullptr)
        return ENGINE_ERR_BAD_ARG;

    *out = {};
    out->device_sample_rate = e->polled.sampleRate.load();
    out->device_buffer_size = e->polled.bufferSize.load();
    out->output_latency_samples = e->polled.outLatency.load();
    out->input_latency_samples = e->polled.inLatency.load();
    out->xruns = e->polled.xruns.load();
    out->cpu = e->tracktionEngine->getDeviceManager().getCpuUsage();

    std::unique_lock lock (e->editMutex, std::try_to_lock);

    if (! lock.owns_lock())
        return ENGINE_ERR_BUSY;

    auto* ctx = e->meteredContext;

    if (ctx == nullptr)
        return ENGINE_ERR_NO_EDIT;

    out->position_sec = ctx->getAudibleTimelineTime().inSeconds();
    out->playing = ctx->isPlaying() ? 1 : 0;

    const int n = juce::jlimit (0, ENGINE_MAX_METER_CHANNELS, e->masterClient.getNumChannelsUsed());
    out->num_channels = n;

    for (int ch = 0; ch < n; ++ch)
        out->peak_db[ch] = e->masterClient.getAndClearAudioLevel (ch).dB;

    return ENGINE_OK;
}

int engine_get_peaks (engine_t* e, int32_t clip_id, int32_t samples_per_bin,
                      float* out, int32_t max_bins, int32_t* out_num_channels)
{
    if (e == nullptr || out == nullptr || max_bins <= 0 || samples_per_bin <= 0)
        return ENGINE_ERR_BAD_ARG;

    juce::File file;
    {
        std::lock_guard lock (e->clipsMutex);
        auto it = e->clips.find (clip_id);

        if (it == e->clips.end())
            return ENGINE_ERR_BAD_ARG;

        file = it->second.file;
    }

    try
    {
        // AudioFormatManager::createReaderFor is safe off the message thread.
        std::unique_ptr<juce::AudioFormatReader> reader (e->formats.createReaderFor (file));

        if (reader == nullptr)
        {
            e->setError ("cannot read " + file.getFullPathName().toStdString());
            return ENGINE_ERR;
        }

        const int numCh = (int) juce::jmin<unsigned int> (reader->numChannels, 2);
        const auto total = reader->lengthInSamples;
        const int numBins = (int) juce::jmin<juce::int64> (max_bins, (total + samples_per_bin - 1) / samples_per_bin);
        constexpr int chunkBins = 64;

        juce::AudioBuffer<float> buf (numCh, samples_per_bin * chunkBins);

        for (int bin0 = 0; bin0 < numBins; bin0 += chunkBins)
        {
            const int bins = juce::jmin (chunkBins, numBins - bin0);
            const auto start = (juce::int64) bin0 * samples_per_bin;
            const int len = (int) juce::jmin<juce::int64> ((juce::int64) bins * samples_per_bin, total - start);

            buf.clear();
            reader->read (&buf, 0, len, start, true, numCh > 1);

            for (int b = 0; b < bins; ++b)
            {
                const int s0 = b * samples_per_bin;
                const int s1 = juce::jmin (len, s0 + samples_per_bin);

                for (int ch = 0; ch < numCh; ++ch)
                {
                    auto range = s1 > s0 ? juce::FloatVectorOperations::findMinAndMax (buf.getReadPointer (ch, s0), s1 - s0)
                                         : juce::Range<float>();
                    float* dst = out + ((size_t) (bin0 + b) * numCh + ch) * 2;
                    dst[0] = range.getStart();
                    dst[1] = range.getEnd();
                }
            }
        }

        if (out_num_channels != nullptr)
            *out_num_channels = numCh;

        return numBins;
    }
    catch (const std::exception& ex)
    {
        e->setError (ex.what());
        return ENGINE_ERR;
    }
}

} // extern "C"
