// C shim over Tracktion Engine. See include/engine_c_api.h for the threading contract.
//
// Real-time rule (pri-0f6tvp1): the only code of ours that runs on the audio thread
// is MeterTapPlugin::applyToBuffer, which does arithmetic and atomic max-updates
// into engine-owned slots: no locks, no allocation, no calls out. Everything else
// Go polls is atomics, or state guarded by a mutex the audio thread never takes.

#include <juce_core/juce_core.h>
#include <juce_events/juce_events.h>
#include <juce_audio_formats/juce_audio_formats.h>
#include <tracktion_engine/tracktion_engine.h>

#include "engine_c_api.h"

#include <algorithm>
#include <array>
#include <climits>
#include <atomic>
#include <cmath>
#include <cstdlib>
#include <map>
#include <vector>
#include <mutex>
#include <string>

namespace te = tracktion;

// Defined in juce_events (mac). JUCEApplication normally calls it; as an embedded
// library we must, or NSApp is nil and [NSApp run] returns immediately.
namespace juce { void initialiseNSApplication(); }

namespace
{
static_assert (std::atomic<float>::is_always_lock_free, "meter slots must be lock-free");

// Peaks written by the audio thread (atomic max), taken-and-cleared by the poller.
struct MeterSlot
{
    std::array<std::atomic<float>, ENGINE_MAX_METER_CHANNELS> peak {};   // linear magnitude
    std::atomic<int> numChannels { 0 };

    void clear() noexcept
    {
        for (auto& p : peak)
            p.store (0.0f, std::memory_order_relaxed);
        numChannels.store (0, std::memory_order_relaxed);
    }

    // Poller side: returns peak dB since the last call and resets it.
    float takeDb (int ch) noexcept
    {
        const float g = peak[(size_t) ch].exchange (0.0f, std::memory_order_acq_rel);
        return g > 0.0f ? juce::Decibels::gainToDecibels (g, -100.0f) : -100.0f;
    }
};

//==============================================================================
// A pass-through plugin placed last in a chain: applies a smoothed gain (used as
// the master fader, so the master meter is post-fader) and publishes per-channel
// peaks into a MeterSlot. The slot is attached by the message thread after the
// plugin is inserted; the audio thread only ever loads the pointer.
class MeterTapPlugin : public te::Plugin
{
public:
    explicit MeterTapPlugin (te::PluginCreationInfo info) : te::Plugin (info) {}
    ~MeterTapPlugin() override { notifyListenersOfDeletion(); }

    static const char* xmlTypeName;

    static juce::ValueTree create()
    {
        juce::ValueTree v (te::IDs::PLUGIN);
        v.setProperty (te::IDs::type, xmlTypeName, nullptr);
        return v;
    }

    juce::String getName() const override                 { return "Meter Tap"; }
    juce::String getPluginType() override                 { return xmlTypeName; }
    juce::String getShortName (int) override              { return "Tap"; }
    juce::String getSelectableDescription() override      { return "Meter Tap"; }
    bool canBeDisabled() override                         { return false; }
    bool shouldMeasureCpuUsage() const noexcept final     { return false; }
    int getNumOutputChannelsGivenInputs (int n) override  { return n; }
    BusLayout getBusses() const override                  { return BusLayout::singlePassThrough(); }

    void initialise (const te::PluginInitialisationInfo& info) override
    {
        smoothed.reset (info.sampleRate, 0.02);
        smoothed.setCurrentAndTargetValue (targetGain.load (std::memory_order_relaxed));
    }

    void deinitialise() override {}

    void applyToBuffer (const te::PluginRenderContext& fc) override
    {
        if (fc.destBuffer == nullptr || fc.bufferNumSamples <= 0)
            return;

        auto& buf = *fc.destBuffer;
        const int start = fc.bufferStartSample, n = fc.bufferNumSamples;

        smoothed.setTargetValue (targetGain.load (std::memory_order_relaxed));

        if (smoothed.isSmoothing())
        {
            const float g0 = smoothed.getCurrentValue();
            const float g1 = smoothed.skip (n);
            buf.applyGainRamp (start, n, g0, g1);
        }
        else if (const float g = smoothed.getTargetValue(); g != 1.0f)
        {
            buf.applyGain (start, n, g);
        }

        if (auto* s = slot.load (std::memory_order_acquire))
        {
            const int numCh = juce::jmin (buf.getNumChannels(), ENGINE_MAX_METER_CHANNELS);
            s->numChannels.store (numCh, std::memory_order_relaxed);

            for (int ch = 0; ch < numCh; ++ch)
            {
                const float pk = buf.getMagnitude (ch, start, n);
                auto& a = s->peak[(size_t) ch];
                float cur = a.load (std::memory_order_relaxed);

                while (pk > cur && ! a.compare_exchange_weak (cur, pk, std::memory_order_acq_rel))
                    ;
            }
        }
    }

    void setGainDb (float db) noexcept
    {
        targetGain.store (juce::Decibels::decibelsToGain (db, -100.0f), std::memory_order_relaxed);
    }

    std::atomic<MeterSlot*> slot { nullptr };

private:
    std::atomic<float> targetGain { 1.0f };
    juce::SmoothedValue<float> smoothed { 1.0f };   // audio thread only (after initialise)

    JUCE_DECLARE_NON_COPYABLE (MeterTapPlugin)
};

const char* MeterTapPlugin::xmlTypeName = "dawMeterTap";

// Device/transport facts refreshed on the message thread, read lock-free by Go.
struct PolledState
{
    std::atomic<double> sampleRate { 0 };
    std::atomic<int> bufferSize { 0 }, outLatency { 0 }, inLatency { 0 }, xruns { 0 };
};

// Engine-wide policy.
//
// Audio CPUs: Tracktion's default spreads the playback graph over every core with
// worker threads. On Apple Silicon those workers are not in the device's audio
// workgroup, get descheduled, and the audio thread overruns waiting for them:
// measured 1 xrun per 10 s with 8 tracks at 3% CPU, versus 0 single-threaded
// (at 1% CPU). So render on the audio thread alone until multi-core rendering
// joins the workgroup. DAW_AUDIO_CPUS overrides, for experiments.
//
// Wave inputs: Tracktion turns the open device's input channels into WaveInputDevices,
// normally as fixed stereo pairs, all enabled. Each enabled one costs a copy, a level
// meter and a retrospective buffer every block, and a fixed grouping can't give one
// track channel 1 and another channels 1+2. So we describe exactly the channel groups
// tracks have asked for (they may overlap: each device copies its own channels from
// the raw input), and nothing else. Outputs stay standard stereo pairs.
struct DawBehaviour : te::EngineBehaviour
{
    int getNumberOfCPUsToUseForAudio() override
    {
        if (auto* v = std::getenv ("DAW_AUDIO_CPUS"))
            return juce::jmax (1, std::atoi (v));
        return 1;
    }

    bool isDescriptionOfWaveDevicesSupported() override  { return true; }

    void describeWaveDevices (std::vector<te::WaveDeviceDescription>& list, juce::AudioIODevice& dev, bool isInput) override
    {
        list.clear();   // Tracktion passes its previous list in

        if (isInput)
        {
            const auto n = (uint32_t) dev.getInputChannelNames().size();

            for (auto [first, count] : inputGroups)
                if (first + count <= n)
                    list.push_back (te::WaveDeviceDescription::withNumChannels ({}, first, count, true));
            return;
        }

        const auto n = (uint32_t) dev.getOutputChannelNames().size();

        for (uint32_t ch = 0; ch < n; ch += 2)
            list.push_back (te::WaveDeviceDescription::withNumChannels ({}, ch, std::min<uint32_t> (2, n - ch), true));
    }

    // (first channel, channel count) pairs; message thread only.
    std::vector<std::pair<uint32_t, uint32_t>> inputGroups;
};

te::TimePosition tp (double s)  { return te::TimePosition::fromSeconds (s); }
te::TimeDuration td (double s)  { return te::TimeDuration::fromSeconds (s); }
} // namespace

struct engine : private juce::Timer
{
    engine()
    {
        auto b = std::make_unique<DawBehaviour>();
        behaviour = b.get();
        tracktionEngine = std::make_unique<te::Engine> ("audio-daw", nullptr, std::move (b));
        tracktionEngine->getPluginManager().createBuiltInType<MeterTapPlugin>();
        formats.registerBasicFormats();
        startTimerHz (20);
    }

    ~engine() override
    {
        stopTimer();
        {
            std::lock_guard lock (editMutex);
            detachAllTrackMeters();
            masterTap = nullptr;
            meteredContext = nullptr;
            edit.reset();
        }
        tracktionEngine.reset();
    }

    // ---- message thread only -------------------------------------------------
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
            meteredContext = edit->getCurrentPlaybackContext();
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

        reconcileInputs();
    }

    // ---- track inputs (message thread) ----------------------------------------
    struct WantedInput
    {
        int kind = ENGINE_INPUT_NONE;
        juce::String device;
        int first = 0, count = 0;
        int monitor = ENGINE_MONITOR_AUTO;
        bool armed = false;
    };

    std::map<int64_t, WantedInput> wantedInputs;
    std::map<int64_t, juce::String> inputState;   // track id -> ready | pending | unavailable

    juce::String currentInputDeviceName() const
    {
        auto& dm = tracktionEngine->getDeviceManager().deviceManager;
        return dm.getCurrentAudioDevice() != nullptr ? dm.getAudioDeviceSetup().inputDeviceName : juce::String();
    }

    static std::pair<int, int> channelRange (te::WaveInputDevice& wi)
    {
        int lo = INT_MAX, n = 0;
        for (const auto& ci : wi.getChannels())
        {
            lo = std::min (lo, ci.indexInDevice);
            ++n;
        }
        return { n > 0 ? lo : -1, n };
    }

    // The Tracktion device for a wish, or null with the reason in `state`.
    te::InputDevice* findInputDevice (const WantedInput& w, juce::String& state)
    {
        auto& dm = tracktionEngine->getDeviceManager();
        state = "unavailable";

        if (w.kind == ENGINE_INPUT_AUDIO)
        {
            auto* dev = dm.deviceManager.getCurrentAudioDevice();

            if (dev == nullptr || w.device != currentInputDeviceName()
                || w.first + w.count > dev->getInputChannelNames().size())
                return nullptr;

            state = "pending";

            for (auto* wi : dm.getWaveInputDevices())
                if (wi->isEnabled() && channelRange (*wi) == std::make_pair (w.first, w.count))
                    return wi;

            return nullptr;
        }

        if (w.kind == ENGINE_INPUT_MIDI)
        {
            for (auto& m : dm.getMidiInDevices())
            {
                if (m->getDeviceType() != te::InputDevice::physicalMidiDevice || m->getName() != w.device)
                    continue;

                state = "pending";

                if (! m->isEnabled())
                {
                    m->setEnabled (true);   // rescans asynchronously
                    return nullptr;
                }

                return m.get();
            }
        }

        return nullptr;
    }

    static te::InputDevice::MonitorMode monitorMode (int m)
    {
        switch (m)
        {
            case ENGINE_MONITOR_OFF: return te::InputDevice::MonitorMode::off;
            case ENGINE_MONITOR_ON:  return te::InputDevice::MonitorMode::on;
            default:                 return te::InputDevice::MonitorMode::automatic;
        }
    }

    // Brings Tracktion's devices and the Edit's input targets in line with
    // wantedInputs. Device-list changes are asynchronous in Tracktion, so this runs
    // on every timer tick and converges over a few of them.
    void reconcileInputs()
    {
        auto& dm = tracktionEngine->getDeviceManager();
        const bool recording = edit != nullptr && edit->getTransport().isRecording();

        // 1. The wave input groups the tracks need on the open device.
        const auto inName = currentInputDeviceName();
        std::vector<std::pair<uint32_t, uint32_t>> groups;

        for (auto& [id, w] : wantedInputs)
            if (w.kind == ENGINE_INPUT_AUDIO && w.device == inName && track (id) != nullptr)
                groups.emplace_back ((uint32_t) w.first, (uint32_t) w.count);

        std::sort (groups.begin(), groups.end());
        groups.erase (std::unique (groups.begin(), groups.end()), groups.end());

        // Rebuilding devices tears down input instances, so never during a take.
        if (groups != behaviour->inputGroups && ! recording && dm.deviceManager.getCurrentAudioDevice() != nullptr)
        {
            behaviour->inputGroups = groups;
            dm.applyWaveDeviceLayout (dm.getCurrentWaveDeviceLayout());   // re-runs describeWaveDevices
        }

        inputState.clear();

        if (edit == nullptr)
            return;

        auto* ctx = edit->getCurrentPlaybackContext();

        if (ctx == nullptr)
            return;

        // 2. Resolve each wish to a device and its instance in this Edit.
        std::map<te::EditItemID, std::pair<int64_t, te::InputDeviceInstance*>> wantedByItem;

        for (auto& [id, w] : wantedInputs)
        {
            auto* t = track (id);

            if (t == nullptr)
                continue;

            juce::String state;
            auto* dev = findInputDevice (w, state);
            auto* inst = dev != nullptr ? ctx->getInputFor (dev) : nullptr;
            inputState[id] = inst != nullptr ? "ready" : state;
            wantedByItem[t->itemID] = { id, inst };
        }

        // 3. Drop targets that are no longer wanted.
        for (auto* inst : ctx->getAllInputs())
            for (auto target : inst->getTargets())
                if (auto it = wantedByItem.find (target); it == wantedByItem.end() || it->second.second != inst)
                    if (! inst->isRecording (target))
                        [[maybe_unused]] auto r = inst->removeTarget (target, nullptr);

        // 4. Add wanted targets; sync arm and monitor state.
        for (auto& [item, entry] : wantedByItem)
        {
            auto [id, inst] = entry;

            if (inst == nullptr)
                continue;

            const auto& w = wantedInputs[id];

            if (! inst->getTargets().contains (item))
            {
                if (auto r = inst->setTarget (item, false, nullptr, 0); ! r)
                {
                    inputState[id] = "unavailable";
                    continue;
                }
            }

            if (inst->isRecordingEnabled (item) != w.armed)
                inst->setRecordingEnabled (item, w.armed);

            auto& dev = inst->getInputDevice();

            if (dev.getMonitorMode() != monitorMode (w.monitor))
                dev.setMonitorMode (monitorMode (w.monitor));
        }
    }

    juce::var inputStatusVar()
    {
        juce::Array<juce::var> out;

        for (auto& [id, w] : wantedInputs)
        {
            auto* t = track (id);

            if (t == nullptr)
                continue;

            auto obj = new juce::DynamicObject();
            obj->setProperty ("trackId", (juce::int64) id);
            auto it = inputState.find (id);
            obj->setProperty ("state", it != inputState.end() ? it->second : juce::String ("pending"));
            obj->setProperty ("armed", w.armed);

            bool monitoring = false;
            if (auto* ctx = edit != nullptr ? edit->getCurrentPlaybackContext() : nullptr)
                for (auto* inst : ctx->getAllInputs())
                    if (inst->getTargets().contains (t->itemID) && inst->isLivePlayEnabled (*t))
                        monitoring = true;

            obj->setProperty ("monitoring", monitoring);
            out.add (juce::var (obj));
        }

        return out;
    }

    using TapPtr = juce::ReferenceCountedObjectPtr<MeterTapPlugin>;

    // Appends a MeterTap to a plugin list (last, so it is post-fader) and attaches
    // it to a slot, if given.
    static TapPtr addTap (te::PluginList& list, MeterSlot* s)
    {
        auto p = list.insertPlugin (MeterTapPlugin::create(), -1);
        TapPtr tap (dynamic_cast<MeterTapPlugin*> (p.get()));

        if (tap == nullptr)
            throw std::runtime_error ("could not create meter tap plugin");

        tap->slot.store (s, std::memory_order_release);
        return tap;
    }

    // ---- per-track meter slots ------------------------------------------------
    // A fixed pool, so the audio thread's slot pointers never move. Assignment
    // happens under editMutex because the poller reads the id table under it.
    // Taps are held by pointer only while their track exists: detach before a
    // track (or the whole Edit) is deleted.
    void attachTrackMeter (int64_t id, TapPtr tap)   // caller holds editMutex
    {
        for (int i = 0; i < ENGINE_MAX_TRACK_METERS; ++i)
        {
            if (! trackSlotUsed[(size_t) i])
            {
                auto& slot = trackSlots[(size_t) i];
                slot.clear();
                trackSlotUsed[(size_t) i] = true;
                trackSlotIds[(size_t) i] = id;
                tap->slot.store (&slot, std::memory_order_release);
                trackTaps[id] = { i, tap };
                return;
            }
        }
        // Pool full: the track plays, it just has no meter.
    }

    void detachTrackMeter (int64_t id)   // caller holds editMutex
    {
        auto it = trackTaps.find (id);

        if (it == trackTaps.end())
            return;

        it->second.second->slot.store (nullptr, std::memory_order_release);
        trackSlotUsed[(size_t) it->second.first] = false;
        trackTaps.erase (it);
    }

    void detachAllTrackMeters()   // caller holds editMutex
    {
        while (! trackTaps.empty())
            detachTrackMeter (trackTaps.begin()->first);
    }

    void installEdit (std::unique_ptr<te::Edit> newEdit, std::map<int64_t, te::EditItemID> newTracks,
                      std::map<int64_t, te::EditItemID> newClips, TapPtr newMasterTap,
                      std::vector<std::pair<int64_t, TapPtr>> newTrackTaps)
    {
        std::lock_guard lock (editMutex);

        if (edit != nullptr)
            edit->getTransport().stop (false, true);

        wantPlaying = false;
        meteredContext = nullptr;
        detachAllTrackMeters();
        masterTap = nullptr;
        edit = std::move (newEdit);
        trackIds = std::move (newTracks);
        clipIds = std::move (newClips);
        masterTap = std::move (newMasterTap);
        masterSlot.clear();
        masterTap->slot.store (&masterSlot, std::memory_order_release);

        for (auto& [id, tap] : newTrackTaps)
            attachTrackMeter (id, tap);

        edit->getTransport().ensureContextAllocated();
        meteredContext = edit->getCurrentPlaybackContext();
    }

    // ---- ID lookups (message thread) -----------------------------------------
    te::AudioTrack* track (int64_t id) const
    {
        if (edit == nullptr) return nullptr;
        auto it = trackIds.find (id);
        return it == trackIds.end() ? nullptr
                                    : dynamic_cast<te::AudioTrack*> (te::findTrackForID (*edit, it->second));
    }

    te::WaveAudioClip* clip (int64_t id) const
    {
        if (edit == nullptr) return nullptr;
        auto it = clipIds.find (id);
        return it == clipIds.end() ? nullptr
                                   : dynamic_cast<te::WaveAudioClip*> (te::findClipForID (*edit, it->second));
    }

    // ---- shared edit-building helpers (message thread, any Edit) ------------
    // The track an insert at `index` among audio tracks should follow; `skip` is a
    // track being moved (excluded from the count).
    static te::Track* precedingFor (te::Edit& ed, int32_t index, te::Track* skip)
    {
        juce::Array<te::AudioTrack*> audio;

        for (auto* t : te::getAudioTracks (ed))
            if (t != skip)
                audio.add (t);

        if (index < 0 || index > audio.size())
            index = audio.size();

        if (index > 0)
            return audio[index - 1];

        // Index 0: after the global tracks (tempo/marker/chord/arranger), before any audio track.
        te::Track* preceding = nullptr;

        for (auto* t : te::getTopLevelTracks (ed))
        {
            if (dynamic_cast<te::AudioTrack*> (t) != nullptr)
                break;
            if (t != skip)
                preceding = t;
        }

        return preceding;
    }

    static void applyTrack (te::AudioTrack& t, const engine_track_desc_t& d)
    {
        if (auto* vp = t.getVolumePlugin())
        {
            vp->setVolumeDb (juce::jlimit (-100.0f, 12.0f, d.gain_db));
            vp->setPan (juce::jlimit (-1.0f, 1.0f, d.pan));
        }

        if (t.isMuted (false) != (d.mute != 0)) t.setMute (d.mute != 0);
        if (t.isSolo (false) != (d.solo != 0))  t.setSolo (d.solo != 0);
    }

    static te::ClipPosition clipPos (const engine_clip_desc_t& d)
    {
        return { { tp (d.start_sec), td (d.length_sec) }, td (d.offset_sec) };
    }

    static bool validClip (const engine_clip_desc_t& d)
    {
        return std::isfinite (d.start_sec) && std::isfinite (d.offset_sec) && std::isfinite (d.length_sec)
            && d.start_sec >= 0 && d.offset_sec >= 0 && d.length_sec > 0;
    }

    // Tracktion plays clips through memory-mapped readers that a background thread
    // fills. A file the cache has not opened yet has no blocks mapped when the
    // rebuilt graph first reads it, which overran the audio thread (measured: one
    // xrun per first use of a file during playback). So open and read it through
    // the cache here, on the message thread, before the graph can need it, and keep
    // that reader so the file stays open.
    void warmFile (const juce::File& file, double offsetSec)
    {
        const auto key = file.getFullPathName();

        if (warmReaders.count (key) == 0)
        {
            te::AudioFile af (*tracktionEngine, file);
            auto r = tracktionEngine->getAudioFileManager().cache.createReader (af);

            if (r == nullptr || r->getSampleRate() <= 0)
                throw std::runtime_error ("unreadable audio file: " + key.toStdString());

            warmReaders[key] = r;
        }

        auto& r = warmReaders[key];
        constexpr int n = 4096;
        const int nch = juce::jlimit (1, 2, r->getNumChannels());
        std::array<std::array<int, n>, 2> scratch {};
        int* dest[2] = { scratch[0].data(), scratch[1].data() };
        r->setReadPosition ((te::SampleCount) (offsetSec * r->getSampleRate()));
        r->readSamples (dest, nch, 0, n, 1000);
    }

    te::WaveAudioClip* insertClip (te::AudioTrack& t, const engine_clip_desc_t& d)
    {
        const juce::File file (juce::String::fromUTF8 (d.path));

        if (! file.existsAsFile())
            throw std::runtime_error ("no such file: " + file.getFullPathName().toStdString());

        warmFile (file, d.offset_sec);

        auto c = t.insertWaveClip (file.getFileNameWithoutExtension(), file, clipPos (d), false);

        if (c == nullptr)
            throw std::runtime_error ("could not insert clip from " + file.getFullPathName().toStdString());

        c->setGainDB (juce::jlimit (-100.0f, 24.0f, d.gain_db));
        return c.get();
    }

    static void setTempo (te::Edit& ed, double bpm, int num, int den)
    {
        if (auto* t = ed.tempoSequence.getTempo (0))
            t->setBpm (juce::jlimit (20.0, 400.0, bpm));

        if (auto* ts = ed.tempoSequence.getTimeSig (0))
        {
            ts->numerator = juce::jlimit (1, 32, num);
            ts->denominator = juce::jlimit (1, 32, den);
        }
    }

    // --------------------------------------------------------------------------
    DawBehaviour* behaviour = nullptr;   // owned by tracktionEngine
    std::unique_ptr<te::Engine> tracktionEngine;

    // Declared before `edit` so they outlive every plugin that points at them.
    MeterSlot masterSlot;
    std::array<MeterSlot, ENGINE_MAX_TRACK_METERS> trackSlots;
    std::array<bool, ENGINE_MAX_TRACK_METERS> trackSlotUsed {};
    std::array<int64_t, ENGINE_MAX_TRACK_METERS> trackSlotIds {};

    std::unique_ptr<te::Edit> edit;
    std::map<int64_t, te::EditItemID> trackIds, clipIds;
    TapPtr masterTap;
    std::map<int64_t, std::pair<int, TapPtr>> trackTaps;   // track id -> (slot, tap)

    // Guards edit/meteredContext swaps against the Go poller. The poller only
    // try_locks, so it can never stall the message thread; the audio thread never takes it.
    std::mutex editMutex;
    te::EditPlaybackContext* meteredContext = nullptr;
    PolledState polled;
    std::atomic<bool> wantPlaying { false };

    juce::AudioFormatManager formats;
    std::map<juce::String, te::AudioFileCache::Reader::Ptr> warmReaders;   // message thread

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

// Same, but fails with NO_EDIT when nothing is loaded.
template <typename Fn>
int withEdit (engine* e, Fn&& fn)
{
    return onMessageThread (e, [&]() -> int
    {
        if (e->edit == nullptr)
            return ENGINE_ERR_NO_EDIT;
        return fn (*e->edit);
    });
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

//==============================================================================
int engine_build_edit (engine_t* e, const engine_edit_desc_t* d)
{
    if (d == nullptr || d->num_tracks < 0 || d->num_clips < 0
        || (d->num_tracks > 0 && d->tracks == nullptr) || (d->num_clips > 0 && d->clips == nullptr))
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        // Build off to the side; only a fully built Edit replaces the live one.
        auto ed = te::createEmptyEdit (*e->tracktionEngine, juce::File());

        for (auto* t : te::getAudioTracks (*ed))
            ed->deleteTrack (t);

        engine::setTempo (*ed, d->tempo_bpm, d->time_sig_num, d->time_sig_den);

        std::map<int64_t, te::EditItemID> tracks, clips;
        std::map<int64_t, te::AudioTrack*> byId;
        std::vector<std::pair<int64_t, engine::TapPtr>> trackTaps;
        te::Track* preceding = engine::precedingFor (*ed, 0, nullptr);

        for (int i = 0; i < d->num_tracks; ++i)
        {
            const auto& tdesc = d->tracks[i];

            if (byId.count (tdesc.id) != 0)
            {
                e->setError ("duplicate track id " + std::to_string (tdesc.id));
                return ENGINE_ERR_BAD_ARG;
            }

            auto t = ed->insertNewAudioTrack (te::TrackInsertPoint (nullptr, preceding), nullptr);

            if (t == nullptr)
                throw std::runtime_error ("could not create track");

            engine::applyTrack (*t, tdesc);
            trackTaps.emplace_back (tdesc.id, engine::addTap (t->pluginList, nullptr));   // slot attached on install
            tracks[tdesc.id] = t->itemID;
            byId[tdesc.id] = t.get();
            preceding = t.get();
        }

        for (int i = 0; i < d->num_clips; ++i)
        {
            const auto& cd = d->clips[i];
            auto it = byId.find (cd.track_id);

            if (it == byId.end() || clips.count (cd.id) != 0 || cd.path == nullptr || ! engine::validClip (cd))
            {
                e->setError ("bad clip " + std::to_string (cd.id));
                return ENGINE_ERR_BAD_ARG;
            }

            clips[cd.id] = e->insertClip (*it->second, cd)->itemID;
        }

        auto tap = engine::addTap (ed->getMasterPluginList(), nullptr);   // slot attached on install
        tap->setGainDb (d->master_gain_db);

        e->installEdit (std::move (ed), std::move (tracks), std::move (clips), std::move (tap), std::move (trackTaps));
        e->wantedInputs.clear();   // a new Edit may reuse track IDs; the host re-sends inputs
        e->reconcileInputs();
        return ENGINE_OK;
    });
}

int engine_set_tempo (engine_t* e, double bpm, int32_t num, int32_t den)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        engine::setTempo (ed, bpm, num, den);
        return ENGINE_OK;
    });
}

int engine_set_master_gain_db (engine_t* e, float db)
{
    return withEdit (e, [&] (te::Edit&) -> int
    {
        if (e->masterTap != nullptr)
            e->masterTap->setGainDb (juce::jlimit (-100.0f, 12.0f, db));
        return ENGINE_OK;
    });
}

int engine_track_add (engine_t* e, const engine_track_desc_t* d, int32_t index)
{
    if (d == nullptr)
        return ENGINE_ERR_BAD_ARG;

    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        if (e->trackIds.count (d->id) != 0)
            return ENGINE_ERR_BAD_ARG;

        auto t = ed.insertNewAudioTrack (te::TrackInsertPoint (nullptr, engine::precedingFor (ed, index, nullptr)), nullptr);

        if (t == nullptr)
            throw std::runtime_error ("could not create track");

        engine::applyTrack (*t, *d);
        auto tap = engine::addTap (t->pluginList, nullptr);
        e->trackIds[d->id] = t->itemID;

        std::lock_guard lock (e->editMutex);
        e->attachTrackMeter (d->id, tap);
        return ENGINE_OK;
    });
}

int engine_track_remove (engine_t* e, int64_t id)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        auto* t = e->track (id);

        if (t == nullptr)
            return ENGINE_ERR_BAD_ARG;

        for (auto* c : t->getClips())
            for (auto it = e->clipIds.begin(); it != e->clipIds.end();)
                it = it->second == c->itemID ? e->clipIds.erase (it) : std::next (it);

        {
            std::lock_guard lock (e->editMutex);
            e->detachTrackMeter (id);
        }

        ed.deleteTrack (t);
        e->trackIds.erase (id);
        e->wantedInputs.erase (id);
        return ENGINE_OK;
    });
}

int engine_track_move (engine_t* e, int64_t id, int32_t index)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        auto* t = e->track (id);

        if (t == nullptr)
            return ENGINE_ERR_BAD_ARG;

        ed.moveTrack (t, te::TrackInsertPoint (nullptr, engine::precedingFor (ed, index, t)));
        return ENGINE_OK;
    });
}

int engine_track_set (engine_t* e, const engine_track_desc_t* d)
{
    if (d == nullptr)
        return ENGINE_ERR_BAD_ARG;

    return withEdit (e, [&] (te::Edit&) -> int
    {
        auto* t = e->track (d->id);

        if (t == nullptr)
            return ENGINE_ERR_BAD_ARG;

        engine::applyTrack (*t, *d);
        return ENGINE_OK;
    });
}

int engine_clip_add (engine_t* e, const engine_clip_desc_t* d)
{
    if (d == nullptr || d->path == nullptr || ! engine::validClip (*d))
        return ENGINE_ERR_BAD_ARG;

    return withEdit (e, [&] (te::Edit&) -> int
    {
        auto* t = e->track (d->track_id);

        if (t == nullptr || e->clipIds.count (d->id) != 0)
            return ENGINE_ERR_BAD_ARG;

        e->clipIds[d->id] = e->insertClip (*t, *d)->itemID;
        return ENGINE_OK;
    });
}

int engine_clip_set (engine_t* e, const engine_clip_desc_t* d)
{
    if (d == nullptr || ! engine::validClip (*d))
        return ENGINE_ERR_BAD_ARG;

    return withEdit (e, [&] (te::Edit&) -> int
    {
        auto* c = e->clip (d->id);
        auto* t = e->track (d->track_id);

        if (c == nullptr || t == nullptr)
            return ENGINE_ERR_BAD_ARG;

        if (c->getTrack() != t && ! c->moveTo (*t))
            throw std::runtime_error ("could not move clip to track");

        c->setPosition (engine::clipPos (*d));
        c->setGainDB (juce::jlimit (-100.0f, 24.0f, d->gain_db));
        return ENGINE_OK;
    });
}

int engine_clip_remove (engine_t* e, int64_t id)
{
    return withEdit (e, [&] (te::Edit&) -> int
    {
        auto* c = e->clip (id);

        if (c == nullptr)
            return ENGINE_ERR_BAD_ARG;

        c->removeFromParent();
        e->clipIds.erase (id);
        return ENGINE_OK;
    });
}

static int writeJSON (engine* e, const juce::var& v, char* out, int32_t out_len);
static juce::var toVar (const juce::StringArray& a);

//==============================================================================
int engine_track_set_input (engine_t* e, int64_t id, const engine_input_desc_t* d)
{
    if (d == nullptr || d->kind < ENGINE_INPUT_NONE || d->kind > ENGINE_INPUT_MIDI
        || d->monitor < ENGINE_MONITOR_AUTO || d->monitor > ENGINE_MONITOR_ON)
        return ENGINE_ERR_BAD_ARG;

    if (d->kind != ENGINE_INPUT_NONE && (d->device == nullptr || *d->device == 0))
        return ENGINE_ERR_BAD_ARG;

    if (d->kind == ENGINE_INPUT_AUDIO && (d->first_channel < 0 || d->num_channels < 1 || d->num_channels > 2))
        return ENGINE_ERR_BAD_ARG;

    const auto device = d->device != nullptr ? juce::String::fromUTF8 (d->device) : juce::String();

    return withEdit (e, [&] (te::Edit&) -> int
    {
        if (e->track (id) == nullptr)
            return ENGINE_ERR_BAD_ARG;

        if (d->kind == ENGINE_INPUT_NONE)
        {
            e->wantedInputs.erase (id);
        }
        else
        {
            auto& w = e->wantedInputs[id];   // keeps `armed`
            w.kind = d->kind;
            w.device = device;
            w.first = d->kind == ENGINE_INPUT_AUDIO ? d->first_channel : 0;
            w.count = d->kind == ENGINE_INPUT_AUDIO ? d->num_channels : 0;
            w.monitor = d->monitor;
        }

        e->reconcileInputs();
        return ENGINE_OK;
    });
}

int engine_track_set_armed (engine_t* e, int64_t id, int32_t armed)
{
    return withEdit (e, [&] (te::Edit&) -> int
    {
        auto it = e->wantedInputs.find (id);

        if (e->track (id) == nullptr || it == e->wantedInputs.end())
            return ENGINE_ERR_BAD_ARG;   // nothing to arm without an input

        it->second.armed = armed != 0;
        e->reconcileInputs();
        return ENGINE_OK;
    });
}

int engine_list_inputs (engine_t* e, char* out, int32_t out_len)
{
    if (out == nullptr || out_len <= 0)
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        auto audio = new juce::DynamicObject();
        audio->setProperty ("device", e->currentInputDeviceName());
        juce::StringArray channels;

        if (auto* dev = e->tracktionEngine->getDeviceManager().deviceManager.getCurrentAudioDevice())
            if (e->currentInputDeviceName().isNotEmpty())
                channels = dev->getInputChannelNames();

        audio->setProperty ("channels", toVar (channels));

        juce::StringArray midi;
        for (auto& m : juce::MidiInput::getAvailableDevices())
            midi.addIfNotAlreadyThere (m.name);

        auto obj = new juce::DynamicObject();
        obj->setProperty ("audio", juce::var (audio));
        obj->setProperty ("midi", toVar (midi));
        return writeJSON (e, juce::var (obj), out, out_len);
    });
}

int engine_input_status (engine_t* e, char* out, int32_t out_len)
{
    if (out == nullptr || out_len <= 0)
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        return writeJSON (e, e->inputStatusVar(), out, out_len);
    });
}

//==============================================================================
int engine_play (engine_t* e)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        e->wantPlaying = true;
        ed.getTransport().play (false);
        return ENGINE_OK;
    });
}

int engine_stop (engine_t* e)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        e->wantPlaying = false;
        ed.getTransport().stop (false, false);
        return ENGINE_OK;
    });
}

int engine_set_position (engine_t* e, double seconds)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        ed.getTransport().setPosition (tp (std::max (0.0, seconds)));
        return ENGINE_OK;
    });
}

int engine_set_looping (engine_t* e, int32_t looping)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        ed.getTransport().looping = looping != 0;
        return ENGINE_OK;
    });
}

int engine_set_loop_range (engine_t* e, double start_sec, double end_sec)
{
    if (! (start_sec >= 0 && end_sec > start_sec))
        return ENGINE_ERR_BAD_ARG;

    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        ed.getTransport().setLoopRange ({ tp (start_sec), tp (end_sec) });
        return ENGINE_OK;
    });
}

//==============================================================================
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

static int writeJSON (engine* e, const juce::var& v, char* out, int32_t out_len)
{
    auto text = juce::JSON::toString (v, true);
    auto bytes = text.getNumBytesAsUTF8();

    if ((int64_t) bytes + 1 > (int64_t) out_len)
    {
        e->setError ("output buffer too small: need " + std::to_string (bytes + 1));
        return ENGINE_ERR_BAD_ARG;
    }

    text.copyToUTF8 (out, (size_t) out_len);
    return ENGINE_OK;
}

static juce::var toVar (const juce::StringArray& a)
{
    juce::Array<juce::var> out;
    for (auto& s : a)
        out.add (s);
    return out;
}

int engine_list_devices (engine_t* e, char* out, int32_t out_len)
{
    if (out == nullptr || out_len <= 0)
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        auto& dm = e->tracktionEngine->getDeviceManager().deviceManager;
        juce::Array<juce::var> types;

        for (auto* type : dm.getAvailableDeviceTypes())
        {
            type->scanForDevices();
            auto ins = type->getDeviceNames (true);
            auto outs = type->getDeviceNames (false);
            auto obj = new juce::DynamicObject();
            obj->setProperty ("type", type->getTypeName());
            obj->setProperty ("inputs", toVar (ins));
            obj->setProperty ("outputs", toVar (outs));
            obj->setProperty ("defaultInput", ins[type->getDefaultDeviceIndex (true)]);
            obj->setProperty ("defaultOutput", outs[type->getDefaultDeviceIndex (false)]);
            types.add (juce::var (obj));
        }

        return writeJSON (e, types, out, out_len);
    });
}

int engine_current_device (engine_t* e, char* out, int32_t out_len)
{
    if (out == nullptr || out_len <= 0)
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        auto& dm = e->tracktionEngine->getDeviceManager().deviceManager;
        auto setup = dm.getAudioDeviceSetup();
        auto obj = new juce::DynamicObject();
        obj->setProperty ("type", dm.getCurrentAudioDeviceType());
        obj->setProperty ("input", "");
        obj->setProperty ("output", "");

        if (auto* dev = dm.getCurrentAudioDevice())
        {
            obj->setProperty ("input", setup.inputDeviceName);
            obj->setProperty ("output", setup.outputDeviceName);
            obj->setProperty ("sampleRate", dev->getCurrentSampleRate());
            obj->setProperty ("bufferSize", dev->getCurrentBufferSizeSamples());
            obj->setProperty ("inputChannels", dev->getActiveInputChannels().countNumberOfSetBits());
            obj->setProperty ("outputChannels", dev->getActiveOutputChannels().countNumberOfSetBits());

            juce::Array<juce::var> rates, sizes;
            for (auto r : dev->getAvailableSampleRates())  rates.add (r);
            for (auto b : dev->getAvailableBufferSizes())  sizes.add (b);
            obj->setProperty ("sampleRates", rates);
            obj->setProperty ("bufferSizes", sizes);
        }

        return writeJSON (e, juce::var (obj), out, out_len);
    });
}

int engine_open_device (engine_t* e, const engine_device_setup_t* d)
{
    if (d == nullptr || d->sample_rate < 0 || d->buffer_size < 0)
        return ENGINE_ERR_BAD_ARG;

    auto str = [] (const char* s) { return s != nullptr ? juce::String::fromUTF8 (s) : juce::String(); };
    auto typeName = str (d->type), inName = str (d->input), outName = str (d->output);

    return onMessageThread (e, [&]() -> int
    {
        auto& dm = e->tracktionEngine->getDeviceManager().deviceManager;
        juce::AudioIODeviceType* type = nullptr;

        for (auto* t : dm.getAvailableDeviceTypes())
            if (typeName.isEmpty() ? t->getTypeName() == dm.getCurrentAudioDeviceType()
                                   : t->getTypeName() == typeName)
                type = t;

        if (type == nullptr)
        {
            e->setError (("no audio device type \"" + typeName + "\"").toStdString());
            return ENGINE_ERR;
        }

        type->scanForDevices();
        auto ins = type->getDeviceNames (true), outs = type->getDeviceNames (false);

        auto pick = [&] (const juce::String& want, const juce::StringArray& names, bool isInput,
                         juce::String& result) -> bool
        {
            if (want.isEmpty())
                result = names[type->getDefaultDeviceIndex (isInput)];
            else if (isInput && want == "none")
                result = {};
            else if (names.contains (want))
                result = want;
            else
            {
                e->setError (((isInput ? "no input device \"" : "no output device \"") + want + "\"").toStdString());
                return false;
            }
            return true;
        };

        juce::String in, outDev;
        if (! pick (inName, ins, true, in) || ! pick (outName, outs, false, outDev))
            return ENGINE_ERR;

        if (type->getTypeName() != dm.getCurrentAudioDeviceType())
            dm.setCurrentAudioDeviceType (type->getTypeName(), true);

        auto setup = dm.getAudioDeviceSetup();
        setup.inputDeviceName = in;
        setup.outputDeviceName = outDev;
        setup.sampleRate = d->sample_rate;     // 0: the device's own choice
        setup.bufferSize = d->buffer_size;
        setup.useDefaultInputChannels = true;
        setup.useDefaultOutputChannels = true;

        auto err = dm.setAudioDeviceSetup (setup, true);

        if (err.isNotEmpty())
        {
            e->setError (err.toStdString());
            return ENGINE_ERR;
        }

        if (dm.getCurrentAudioDevice() == nullptr)
        {
            e->setError ("the device did not open");
            return ENGINE_ERR;
        }

        return ENGINE_OK;
    });
}

int engine_get_meters (engine_t* e, engine_meters_t* out,
                       engine_track_meter_t* tracks, int32_t max_tracks, int32_t* num_tracks)
{
    if (e == nullptr || out == nullptr || (max_tracks > 0 && tracks == nullptr))
        return ENGINE_ERR_BAD_ARG;

    if (num_tracks != nullptr)
        *num_tracks = 0;

    *out = {};
    out->device_sample_rate = e->polled.sampleRate.load();
    out->device_buffer_size = e->polled.bufferSize.load();
    out->output_latency_samples = e->polled.outLatency.load();
    out->input_latency_samples = e->polled.inLatency.load();
    out->xruns = e->polled.xruns.load();
    out->cpu = e->tracktionEngine->getDeviceManager().getCpuUsage();

    // Only the context pointer needs the lock (it is swapped with the Edit); the
    // peaks are atomics shared with the audio thread, which never takes this lock.
    std::unique_lock lock (e->editMutex, std::try_to_lock);

    if (! lock.owns_lock())
        return ENGINE_ERR_BUSY;

    auto* ctx = e->meteredContext;

    if (ctx == nullptr)
        return ENGINE_ERR_NO_EDIT;

    out->position_sec = ctx->getAudibleTimelineTime().inSeconds();
    out->playing = ctx->isPlaying() ? 1 : 0;

    auto& slot = e->masterSlot;
    const int n = juce::jlimit (0, ENGINE_MAX_METER_CHANNELS, slot.numChannels.load (std::memory_order_relaxed));
    out->num_channels = n;

    for (int ch = 0; ch < n; ++ch)
        out->peak_db[ch] = slot.takeDb (ch);

    int count = 0;

    for (int i = 0; i < ENGINE_MAX_TRACK_METERS && count < max_tracks; ++i)
    {
        if (! e->trackSlotUsed[(size_t) i])
            continue;

        auto& ts = e->trackSlots[(size_t) i];
        auto& tm = tracks[count++];
        tm = {};
        tm.track_id = e->trackSlotIds[(size_t) i];
        tm.num_channels = juce::jlimit (0, ENGINE_MAX_TRACK_METER_CHANNELS, ts.numChannels.load (std::memory_order_relaxed));

        for (int ch = 0; ch < tm.num_channels; ++ch)
            tm.peak_db[ch] = ts.takeDb (ch);
    }

    if (num_tracks != nullptr)
        *num_tracks = count;

    return ENGINE_OK;
}

int engine_audio_file_info (engine_t* e, const char* path, engine_audio_info_t* out)
{
    if (e == nullptr || path == nullptr || out == nullptr)
        return ENGINE_ERR_BAD_ARG;

    try
    {
        const juce::File file (juce::String::fromUTF8 (path));
        std::unique_ptr<juce::AudioFormatReader> reader (e->formats.createReaderFor (file));

        if (reader == nullptr || reader->sampleRate <= 0)
        {
            e->setError ("unsupported or missing audio file: " + file.getFullPathName().toStdString());
            return ENGINE_ERR;
        }

        *out = {};
        out->sample_rate = reader->sampleRate;
        out->num_channels = (int32_t) reader->numChannels;
        out->num_frames = reader->lengthInSamples;
        out->length_sec = (double) reader->lengthInSamples / reader->sampleRate;
        return ENGINE_OK;
    }
    catch (const std::exception& ex)
    {
        e->setError (ex.what());
        return ENGINE_ERR;
    }
}

int engine_get_peaks (engine_t* e, const char* path, int32_t samples_per_bin,
                      float* out, int32_t max_bins, int32_t* out_num_channels)
{
    if (e == nullptr || path == nullptr || out == nullptr || max_bins <= 0 || samples_per_bin <= 0)
        return ENGINE_ERR_BAD_ARG;

    const juce::File file (juce::String::fromUTF8 (path));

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
