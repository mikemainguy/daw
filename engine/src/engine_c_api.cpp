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
#include "coreaudio_inputs.h"
#include "effects.h"
#include "tempo.h"

#include <algorithm>
#include <array>
#include <climits>
#include <functional>
#include <optional>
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
// Input meters (iss-3n5n0cg): a second callback on the open device sees every
// active input channel, whatever is armed or monitored, and keeps a peak per
// channel. The audio thread only does atomic max-updates (pri-0f6tvp1); readers
// take-and-clear. Channels are as the callback gets them: the device's active
// input channels, packed.
struct InputPeakTap : public juce::AudioIODeviceCallback
{
    static constexpr int maxChannels = 128;
    std::array<std::atomic<float>, maxChannels> peak {};
    std::atomic<int> numChannels { 0 };

    void audioDeviceIOCallbackWithContext (const float* const* in, int numIn, float* const* out, int numOut,
                                           int numSamples, const juce::AudioIODeviceCallbackContext&) override
    {
        for (int i = 0; i < numOut; ++i)
            if (out[i] != nullptr)
                juce::FloatVectorOperations::clear (out[i], numSamples);   // we add nothing to the output

        const int n = std::min (numIn, maxChannels);
        numChannels.store (n, std::memory_order_relaxed);

        for (int ch = 0; ch < n; ++ch)
        {
            if (in[ch] == nullptr)
                continue;

            const auto r = juce::FloatVectorOperations::findMinAndMax (in[ch], numSamples);
            const float m = std::max (std::abs (r.getStart()), std::abs (r.getEnd()));
            auto& p = peak[(size_t) ch];
            float cur = p.load (std::memory_order_relaxed);

            while (m > cur && ! p.compare_exchange_weak (cur, m, std::memory_order_acq_rel, std::memory_order_relaxed))
            {
            }
        }
    }

    void audioDeviceAboutToStart (juce::AudioIODevice*) override  {}
    void audioDeviceStopped() override                            { numChannels.store (0, std::memory_order_relaxed); }

    float take (int ch) noexcept { return peak[(size_t) ch].exchange (0.0f, std::memory_order_acq_rel); }
};

// Which input-tap channels each track with an audio input reads, built on the
// message thread and read lock-free by the meter poll (a momentarily mixed
// entry while it changes is harmless for a meter).
struct InputMeterMap
{
    struct Entry
    {
        std::atomic<int64_t> trackId { 0 };
        std::atomic<int> count { 0 };
        std::array<std::atomic<int>, 2> ch {};
    };

    std::array<Entry, ENGINE_MAX_TRACK_METERS> entries {};
    std::atomic<int> size { 0 };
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

    // Only in low-latency monitoring: otherwise a bypassed plugin keeps its place
    // (and its delay), so bypassing doesn't shift a track in time.
    bool shouldBypassedPluginsBeRemovedFromPlaybackGraph() override  { return daw::fx::lowLatency().active; }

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

    // Recording: takes go to recordFolder as take-<date>-<time>-<takeName(track)>.wav.
    // Message thread only.
    juce::File recordFolder;
    std::function<juce::String (te::Track&)> takeName;

    juce::File getDefaultFolderForAudioRecordings (te::Edit&) override  { return recordFolder; }

    juce::File getFileForNewAudioRecording (te::Track& t, const juce::String& ext) override
    {
        if (! recordFolder.isDirectory())
            return {};

        auto stem = "take-" + juce::Time::getCurrentTime().formatted ("%Y%m%d-%H%M%S");

        if (takeName)
            if (auto n = takeName (t); n.isNotEmpty())
                stem << "-" << n;

        return recordFolder.getNonexistentChildFile (stem, ext, false);
    }
};

te::TimePosition tp (double s)  { return te::TimePosition::fromSeconds (s); }
te::TimeDuration td (double s)  { return te::TimeDuration::fromSeconds (s); }
} // namespace

struct engine : private juce::Timer, private te::TransportControl::Listener
{
    // Go's clips and the Tracktion clips that play them; see restack().
    struct ClipModel
    {
        int64_t track = 0;
        juce::File file;
        double start = 0, offset = 0, length = 0;
        float gainDb = 0;
        int64_t layer = 0;
    };

    struct Segment
    {
        double start = 0, offset = 0, length = 0;
        double fadeIn = 0, fadeOut = 0;   // crossfades where the heard clip changes
        te::EditItemID item;
    };

    struct Clips
    {
        std::map<int64_t, ClipModel> models;                // what Go asked for
        std::map<int64_t, std::vector<Segment>> segments;   // what plays it
    };

    engine()
    {
        auto b = std::make_unique<DawBehaviour>();
        behaviour = b.get();
        behaviour->takeName = [this] (te::Track& t)
        {
            auto id = goTrackId (t);
            return id ? "t" + juce::String (*id) : juce::String();
        };
        tracktionEngine = std::make_unique<te::Engine> ("audio-daw", nullptr, std::move (b));
        tracktionEngine->getPluginManager().createBuiltInType<MeterTapPlugin>();

        // Tracktion's first MIDI scan otherwise waits for the 4 s hot-plug timer,
        // and the device rebuild it triggers would end a take started before it.
        // Scan as soon as the message loop runs. (Also undoes a scan interval of 0
        // left in the settings by a crash during a take; see startRecordPass.)
        auto& dm = tracktionEngine->getDeviceManager();
        dm.setMidiDeviceScanIntervalSeconds (midiScanSeconds);
        dm.rescanMidiDeviceList();
        dm.deviceManager.addAudioCallback (&inputTap);
        formats.registerBasicFormats();
        startTimerHz (20);
    }

    ~engine() override
    {
        stopTimer();
        tracktionEngine->getDeviceManager().deviceManager.removeAudioCallback (&inputTap);
        daw::plugins::windows().closeAll();   // they hold plugins of the edit
        daw::fx::pending().clear();
        {
            std::lock_guard lock (editMutex);
            detachAllTrackMeters();
            masterTap = nullptr;
            meteredContext = nullptr;
            recordedClips.clear();

            if (edit != nullptr)
                edit->getTransport().removeListener (this);

            edit.reset();
        }
        tracktionEngine.reset();
    }

    // ---- message thread only -------------------------------------------------
    void timerCallback() override
    {
        daw::fx::applyPending();   // plugin values waiting for their instance
        updateInputMeterMap();
        updateLowLatency();

        // Tracktion stops transports when it rebuilds devices (e.g. its first MIDI
        // scan after startup). The user's intent lives here, so resync to it.
        if (edit != nullptr && wantPlaying.load() && ! recordPass)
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

        collectTakes();
        reconcileInputs();
    }

    // ---- recording (message thread) -------------------------------------------
    struct Take
    {
        int64_t trackId;
        juce::String path;
        double start, offset, length;
    };

    // A device-list rebuild during a take loses it: Tracktion clears the playback
    // graph before stopping the recordings, which then look empty and are deleted.
    // So nothing of ours rebuilds devices during a pass, and Tracktion's MIDI
    // hot-plug scan pauses until it ends. (An audio device vanishing still loses it.)
    static constexpr int midiScanSeconds = 4;

    bool recordPass = false;                    // started, and not every take handed over yet
    bool stopRequested = false;                 // engine_stop ended the pass, rather than something else
    bool interrupted = false;                   // the last pass ended without engine_stop; for the next poll
    std::vector<te::Clip::Ptr> recordedClips;   // Tracktion's clips for finished takes
    std::vector<Take> finishedTakes;            // waiting for engine_record_poll

    std::optional<int64_t> goTrackId (const te::Track& t) const
    {
        for (auto& [id, item] : trackIds)
            if (item == t.itemID)
                return id;
        return std::nullopt;
    }

    // Called on the message thread from inside Tracktion's stop. The clips are
    // still in use there, so they are only collected on the next tick.
    void recordingFinished (te::InputDeviceInstance&, te::EditItemID,
                            const juce::ReferenceCountedArray<te::Clip>& clips) override
    {
        for (auto* c : clips)
            recordedClips.emplace_back (c);
    }

    bool anyInputRecording() const
    {
        if (auto* ctx = edit != nullptr ? edit->getCurrentPlaybackContext() : nullptr)
            for (auto* inst : ctx->getAllInputs())
                if (inst->isRecording())
                    return true;
        return false;
    }

    // Once a pass has fully stopped, turns Tracktion's recorded clips into takes
    // for Go and removes them: the clips come back from Go's model with Go's IDs.
    void collectTakes()
    {
        if (edit == nullptr)
        {
            recordedClips.clear();
            endRecordPass();
            return;
        }

        auto& tr = edit->getTransport();

        if (tr.isRecording() || tr.isRecordingStopping() || anyInputRecording())
            return;

        for (auto& c : recordedClips)
        {
            auto* wc = dynamic_cast<te::WaveAudioClip*> (c.get());
            auto* t = c->getTrack();

            if (wc != nullptr && t != nullptr)
            {
                if (auto id = goTrackId (*t))
                {
                    auto pos = c->getPosition();
                    finishedTakes.push_back ({ *id, wc->getOriginalFile().getFullPathName(),
                                               pos.getStart().inSeconds(), pos.getOffset().inSeconds(),
                                               pos.getLength().inSeconds() });
                }
            }

            c->removeFromParent();
        }

        recordedClips.clear();
        endRecordPass();
    }

    void startRecordPass()
    {
        recordPass = true;
        stopRequested = interrupted = false;
        tracktionEngine->getDeviceManager().setMidiDeviceScanIntervalSeconds (0);
    }

    void endRecordPass()
    {
        if (! recordPass)
            return;

        interrupted = ! stopRequested;
        recordPass = stopRequested = false;
        tracktionEngine->getDeviceManager().setMidiDeviceScanIntervalSeconds (midiScanSeconds);
    }

    juce::var recordStateVar() const
    {
        juce::Array<juce::var> takes;

        for (auto& t : finishedTakes)
        {
            auto obj = new juce::DynamicObject();
            obj->setProperty ("trackId", (juce::int64) t.trackId);
            obj->setProperty ("path", t.path);
            obj->setProperty ("startSec", t.start);
            obj->setProperty ("offsetSec", t.offset);
            obj->setProperty ("lengthSec", t.length);
            takes.add (juce::var (obj));
        }

        auto obj = new juce::DynamicObject();
        obj->setProperty ("recording", recordPass);
        obj->setProperty ("interrupted", interrupted);
        obj->setProperty ("takes", takes);
        return juce::var (obj);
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

    // The input devices that are open: our aggregate's members, or the one device.
    juce::StringArray openInputDevices() const
    {
        const auto in = currentInputDeviceName();

        if (in.isEmpty())
            return {};

        if (in != daw::coreaudio::aggregateName)
            return { in };

        juce::StringArray out;
        for (auto& m : inputAggregate.members())
            out.add (juce::String::fromUTF8 (m.c_str()));
        return out;
    }

    // Where a device's channels start among the open device's input channels, and
    // how many it has; nullopt when the device is not open.
    std::optional<std::pair<int, int>> inputChannelsOf (const juce::String& device) const
    {
        const auto in = currentInputDeviceName();
        auto* dev = tracktionEngine->getDeviceManager().deviceManager.getCurrentAudioDevice();

        if (dev == nullptr || in.isEmpty() || device.isEmpty())
            return std::nullopt;

        if (in == daw::coreaudio::aggregateName)
        {
            const auto off = inputAggregate.offsetOf (device.toStdString());

            if (off < 0)
                return std::nullopt;

            return std::make_pair (off, inputAggregate.channelsOf (device.toStdString()));
        }

        if (device != in)
            return std::nullopt;

        return std::make_pair (0, dev->getInputChannelNames().size());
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
            auto chans = inputChannelsOf (w.device);

            if (! chans || w.first + w.count > chans->second)
                return nullptr;

            state = "pending";

            for (auto* wi : dm.getWaveInputDevices())
                if (wi->isEnabled() && channelRange (*wi) == std::make_pair (chans->first + w.first, w.count))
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
                    if (! recordPass)   // enabling rebuilds the device list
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
        const bool recording = recordPass || (edit != nullptr && edit->getTransport().isRecording());

        // 1. The wave input groups the tracks need on the open device.
        std::vector<std::pair<uint32_t, uint32_t>> groups;

        for (auto& [id, w] : wantedInputs)
            if (w.kind == ENGINE_INPUT_AUDIO && track (id) != nullptr)
                if (auto chans = inputChannelsOf (w.device); chans && w.first + w.count <= chans->second)
                    groups.emplace_back ((uint32_t) (chans->first + w.first), (uint32_t) w.count);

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

            // MIDI records once there are MIDI clips (iss-946b8qx); until then it only monitors.
            const bool rec = w.armed && w.kind == ENGINE_INPUT_AUDIO;

            if (inst->isRecordingEnabled (item) != rec)
                inst->setRecordingEnabled (item, rec);

            auto& dev = inst->getInputDevice();

            if (dev.getMonitorMode() != monitorMode (w.monitor))
                dev.setMonitorMode (monitorMode (w.monitor));
        }
    }

    // Rebuilds which input-tap channels each audio-input track reads: device
    // channel d is the k-th active input channel of the open device.
    void updateInputMeterMap()
    {
        auto* dev = tracktionEngine->getDeviceManager().deviceManager.getCurrentAudioDevice();
        const auto active = dev != nullptr ? dev->getActiveInputChannels() : juce::BigInteger();
        int n = 0;

        for (auto& [id, w] : wantedInputs)
        {
            if (w.kind != ENGINE_INPUT_AUDIO || n >= ENGINE_MAX_TRACK_METERS)
                continue;

            auto chans = inputChannelsOf (w.device);

            if (! chans || w.first + w.count > chans->second)
                continue;

            auto& en = inputMeterMap.entries[(size_t) n];
            int count = 0;

            for (int k = 0; k < std::min (w.count, 2); ++k)
            {
                const int d = chans->first + w.first + k;

                if (active[d])
                    en.ch[(size_t) count++].store (active.countNumberOfSetBits() - (active >> d).countNumberOfSetBits(),
                                                   std::memory_order_relaxed);
            }

            if (count == 0)
                continue;

            en.trackId.store (id, std::memory_order_relaxed);
            en.count.store (count, std::memory_order_relaxed);
            ++n;
        }

        inputMeterMap.size.store (n, std::memory_order_release);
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

            if (w.kind == ENGINE_INPUT_AUDIO)
                if (auto g = daw::coreaudio::inputGain (w.device.toStdString(), w.first, w.count))
                    obj->setProperty ("gain", *g);   // absent: the device has no software gain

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

    // Low-latency monitoring (iss-frach61). Tracktion lines every track up with
    // the slowest plugin in the Edit, live inputs included: one pitch shifter
    // anywhere put ~90 ms between a mic and the headphones. While any track plays
    // its live input, effects adding more than the limit are switched off and,
    // with every bypassed effect, taken out of the graph. Left alone mid-take.
    struct LowLatency { bool on = true; double limit = 0.010; } lowLatency;

    bool anyLive()
    {
        auto* ctx = edit != nullptr ? edit->getCurrentPlaybackContext() : nullptr;

        if (ctx == nullptr)
            return false;

        for (auto& [id, w] : wantedInputs)
            if (auto* t = track (id))
                for (auto* inst : ctx->getAllInputs())
                    if (inst->getTargets().contains (t->itemID) && inst->isLivePlayEnabled (*t))
                        return true;

        return false;
    }

    void updateLowLatency()
    {
        if (edit == nullptr || recordPass || edit->getTransport().isRecording())
            return;

        const bool live = lowLatency.on && anyLive();
        std::set<int64_t> skip;

        if (live)
            for (auto* t : te::getAudioTracks (*edit))
                for (auto* p : t->pluginList)
                    if (auto id = daw::fx::effectId (*p); id != 0 && p->getLatencySeconds() > lowLatency.limit)
                        skip.insert (id);

        auto& ll = daw::fx::lowLatency();

        if (live == ll.active && skip == ll.skipped)
            return;

        ll.active = live;
        ll.skipped = skip;

        for (auto* t : te::getAudioTracks (*edit))
            for (auto* p : t->pluginList)
                if (auto id = daw::fx::effectId (*p); id != 0 && p->isEnabled() != daw::fx::wantEnabled (id))
                    p->setEnabled (daw::fx::wantEnabled (id));

        edit->restartPlayback();
        daw::fx::rebuilt();   // plugins put back are prepared again
    }

    void installEdit (std::unique_ptr<te::Edit> newEdit, std::map<int64_t, te::EditItemID> newTracks,
                      Clips newClips, TapPtr newMasterTap,
                      std::vector<std::pair<int64_t, TapPtr>> newTrackTaps)
    {
        daw::plugins::windows().closeAll();   // they hold plugins of the old edit
        if (edit != nullptr)
            daw::fx::forgetEdit (*edit);      // so does this
        std::lock_guard lock (editMutex);

        if (edit != nullptr)
        {
            // Go never rebuilds during a pass; if it happens anyway, the pass is lost.
            edit->getTransport().stop (recordPass, true);
            edit->getTransport().removeListener (this);
        }

        recordedClips.clear();
        endRecordPass();
        interrupted = false;
        wantPlaying = false;
        meteredContext = nullptr;
        detachAllTrackMeters();
        masterTap = nullptr;
        edit = std::move (newEdit);
        trackIds = std::move (newTracks);
        clipState = std::move (newClips);
        masterTap = std::move (newMasterTap);
        masterSlot.clear();
        masterTap->slot.store (&masterSlot, std::memory_order_release);

        for (auto& [id, tap] : newTrackTaps)
            attachTrackMeter (id, tap);

        applyMetronome (*edit);
        edit->getTransport().addListener (this);
        edit->getTransport().ensureContextAllocated();
        meteredContext = edit->getCurrentPlaybackContext();
    }

    // ---- metronome (message thread) ------------------------------------------
    struct Metronome
    {
        bool on = false, recordOnly = false;
        float level = 0.6f;
        int countInBars = 0;
    } metronome;

    void applyMetronome (te::Edit& ed)
    {
        ed.clickTrackEnabled = metronome.on;
        ed.clickTrackRecordingOnly = metronome.recordOnly;
        ed.clickTrackEmphasiseBars = true;
        ed.setClickTrackVolume (metronome.level);
        ed.setCountInMode (metronome.countInBars >= 2 ? te::Edit::CountIn::twoBar
                           : metronome.countInBars == 1 ? te::Edit::CountIn::oneBar
                                                        : te::Edit::CountIn::none);
    }

    // ---- ID lookups (message thread) -----------------------------------------
    te::AudioTrack* track (int64_t id) const
    {
        if (edit == nullptr) return nullptr;
        auto it = trackIds.find (id);
        return it == trackIds.end() ? nullptr
                                    : dynamic_cast<te::AudioTrack*> (te::findTrackForID (*edit, it->second));
    }

    // ---- clips and stacking (message thread, any Edit) ------------------------
    // Clips on a track may overlap. The top one (highest layer, then ID) is heard,
    // and one below only where nothing above covers it (que-smwjfjd: a new take goes
    // on top, the old clip stays underneath). Go sets layers. Tracktion would mix
    // overlapping clips, so each Go clip plays as one Tracktion clip per visible part.
    static constexpr double minSegment = 1.0e-4;   // shorter visible slivers are dropped
    // Where one clip's heard part ends exactly where another's begins (a take cut
    // by one above it, a comped section), the two overlap by up to this much and
    // crossfade, so the cut does not click (iss-brwckm1). Each side extends only
    // within its own clip; a clip's own start or end with nothing under it stays a
    // hard edge.
    static constexpr double crossfade = 0.004;

    static void removeSegments (te::Edit& ed, std::vector<Segment>& segs)
    {
        for (auto& sg : segs)
            if (auto* c = te::findClipForID (ed, sg.item))
                c->removeFromParent();
        segs.clear();
    }

    // Recomputes which parts of each clip on the track are heard and updates only
    // the Tracktion clips whose parts changed (a gain change just sets gain).
    void restack (te::AudioTrack& t, int64_t trackId, Clips& cs)
    {
        std::vector<std::pair<std::pair<int64_t, int64_t>, int64_t>> order;   // ((layer, id), id), top first

        for (auto& [id, m] : cs.models)
            if (m.track == trackId)
                order.push_back ({ { m.layer, id }, id });

        std::sort (order.begin(), order.end(), [] (auto& a, auto& b) { return a.first > b.first; });
        std::vector<std::pair<double, double>> covered;   // sorted, disjoint
        std::map<int64_t, std::vector<Segment>> wanted;

        for (auto& [key, id] : order)
        {
            const auto& m = cs.models.at (id);

            const double end = m.start + m.length;
            std::vector<Segment> want;
            auto add = [&] (double a, double b)
            {
                if (b - a >= minSegment)
                    want.push_back ({ a, m.offset + (a - m.start), b - a, {} });
            };

            double cur = m.start;

            for (auto [cs0, ce0] : covered)
            {
                if (ce0 <= cur)
                    continue;
                if (cs0 >= end)
                    break;
                if (cs0 > cur)
                    add (cur, cs0);
                cur = std::max (cur, ce0);
                if (cur >= end)
                    break;
            }

            if (cur < end)
                add (cur, end);

            covered.emplace_back (m.start, end);
            std::sort (covered.begin(), covered.end());
            std::vector<std::pair<double, double>> merged;

            for (auto r : covered)
            {
                if (! merged.empty() && r.first <= merged.back().second)
                    merged.back().second = std::max (merged.back().second, r.second);
                else
                    merged.push_back (r);
            }

            covered = std::move (merged);
            wanted[id] = std::move (want);
        }

        // Crossfade at every cut: a heard part that ends where another begins.
        struct Piece { int64_t id; size_t i; double start, end; };
        std::vector<Piece> pieces;

        for (auto& [id, ws] : wanted)
            for (size_t i = 0; i < ws.size(); ++i)
                pieces.push_back ({ id, i, ws[i].start, ws[i].start + ws[i].length });

        std::sort (pieces.begin(), pieces.end(), [] (auto& a, auto& b) { return a.start < b.start; });

        for (size_t k = 1; k < pieces.size(); ++k)
        {
            auto& a = pieces[k - 1];
            auto& b = pieces[k];

            if (a.id == b.id || std::abs (a.end - b.start) > 1.0e-9)
                continue;

            const auto& ma = cs.models.at (a.id);
            const auto& mb = cs.models.at (b.id);
            // Half the overlap at most from each side, and never past the
            // neighbouring part (both are at least minSegment long).
            const double ha = std::clamp (std::min (ma.start + ma.length - a.end, b.end - b.start), 0.0, crossfade / 2);
            const double hb = std::clamp (std::min (b.start - mb.start, a.end - a.start), 0.0, crossfade / 2);

            if (ha + hb <= 0)
                continue;

            auto& sa = wanted[a.id][a.i];
            auto& sb = wanted[b.id][b.i];
            sa.length += ha;
            sa.fadeOut = ha + hb;
            sb.start -= hb;
            sb.offset -= hb;
            sb.length += hb;
            sb.fadeIn = ha + hb;
        }

        for (auto& [key, id] : order)
            applySegments (t, cs.models.at (id), wanted[id], cs.segments[id]);
    }

    void applySegments (te::AudioTrack& t, const ClipModel& m, std::vector<Segment>& want, std::vector<Segment>& have)
    {
        auto& ed = t.edit;
        auto near = [] (double a, double b) { return std::abs (a - b) < 1.0e-9; };
        bool same = want.size() == have.size();

        for (size_t i = 0; same && i < want.size(); ++i)
        {
            auto* c = te::findClipForID (ed, have[i].item);
            same = c != nullptr && c->getTrack() == &t
                && near (want[i].start, have[i].start) && near (want[i].offset, have[i].offset)
                && near (want[i].length, have[i].length)
                && near (want[i].fadeIn, have[i].fadeIn) && near (want[i].fadeOut, have[i].fadeOut);
        }

        if (same)
        {
            for (auto& sg : have)
                if (auto* c = dynamic_cast<te::WaveAudioClip*> (te::findClipForID (ed, sg.item)))
                    if (c->getGainDB() != m.gainDb)
                        c->setGainDB (m.gainDb);
            return;
        }

        removeSegments (ed, have);

        for (auto& w : want)
        {
            te::ClipPosition pos { { tp (w.start), td (w.length) }, td (w.offset) };
            auto c = t.insertWaveClip (m.file.getFileNameWithoutExtension(), m.file, pos, false);

            if (c == nullptr)
                throw std::runtime_error ("could not insert clip from " + m.file.getFullPathName().toStdString());

            c->setGainDB (m.gainDb);
            if (w.fadeIn > 0 || w.fadeOut > 0)
            {
                // Equal-power-ish curves: two different takes keep their level through the cut.
                c->setFadeInType (te::AudioFadeCurve::convex);
                c->setFadeOutType (te::AudioFadeCurve::convex);
                c->setFadeIn (td (w.fadeIn));
                c->setFadeOut (td (w.fadeOut));
            }
            w.item = c->itemID;
        }

        have = std::move (want);
    }

    // Checks and opens the file of a new clip; throws if it can't be played.
    ClipModel clipModel (const engine_clip_desc_t& d)
    {
        const juce::File file (juce::String::fromUTF8 (d.path));

        if (! file.existsAsFile())
            throw std::runtime_error ("no such file: " + file.getFullPathName().toStdString());

        warmFile (file, d.offset_sec);
        return { d.track_id, file, d.start_sec, d.offset_sec, d.length_sec, juce::jlimit (-100.0f, 24.0f, d.gain_db), d.layer };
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
        daw::fx::apply (t, daw::fx::parse (d.effects_json, t.edit.engine));

        if (auto* vp = t.getVolumePlugin())
        {
            vp->setVolumeDb (juce::jlimit (-100.0f, 12.0f, d.gain_db));
            vp->setPan (juce::jlimit (-1.0f, 1.0f, d.pan));
        }

        if (t.isMuted (false) != (d.mute != 0)) t.setMute (d.mute != 0);
        if (t.isSolo (false) != (d.solo != 0))  t.setSolo (d.solo != 0);
    }

    static bool validClip (const engine_clip_desc_t& d)
    {
        return std::isfinite (d.start_sec) && std::isfinite (d.offset_sec) && std::isfinite (d.length_sec)
            && d.start_sec >= 0 && d.offset_sec >= 0 && d.length_sec > 0 && d.layer >= 0;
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
    InputPeakTap inputTap;
    InputMeterMap inputMeterMap;
    std::map<int64_t, te::EditItemID> trackIds;
    Clips clipState;
    TapPtr masterTap;
    std::map<int64_t, std::pair<int, TapPtr>> trackTaps;   // track id -> (slot, tap)

    // Guards edit/meteredContext swaps against the Go poller. The poller only
    // try_locks, so it can never stall the message thread; the audio thread never takes it.
    std::mutex editMutex;
    te::EditPlaybackContext* meteredContext = nullptr;
    PolledState polled;
    std::atomic<bool> wantPlaying { false };

    daw::coreaudio::InputAggregate inputAggregate;   // message thread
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

        std::map<int64_t, te::EditItemID> tracks;
        engine::Clips clips;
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

            if (it == byId.end() || clips.models.count (cd.id) != 0 || cd.path == nullptr || ! engine::validClip (cd))
            {
                e->setError ("bad clip " + std::to_string (cd.id));
                return ENGINE_ERR_BAD_ARG;
            }

            clips.models[cd.id] = e->clipModel (cd);
        }

        for (auto& [id, t] : byId)
            e->restack (*t, id, clips);

        auto tap = engine::addTap (ed->getMasterPluginList(), nullptr);   // slot attached on install
        tap->setGainDb (d->master_gain_db);

        e->installEdit (std::move (ed), std::move (tracks), std::move (clips), std::move (tap), std::move (trackTaps));
        daw::fx::rebuilt();
        daw::fx::applyPending();   // instances made while wiring the new edit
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

int engine_set_metronome (engine_t* e, int32_t on, float level, int32_t record_only, int32_t count_in_bars)
{
    if (! std::isfinite (level) || count_in_bars < 0 || count_in_bars > 2)
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        e->metronome = { on != 0, record_only != 0, juce::jlimit (0.2f, 1.0f, level), (int) count_in_bars };

        if (e->edit != nullptr)
            e->applyMetronome (*e->edit);

        return ENGINE_OK;
    });
}

int engine_set_low_latency (engine_t* e, int32_t on, float limit_ms)
{
    if (! std::isfinite (limit_ms) || limit_ms < 0 || limit_ms > 1000)
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        e->lowLatency = { on != 0, limit_ms / 1000.0 };
        e->updateLowLatency();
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

        auto& cs = e->clipState;

        for (auto it = cs.models.begin(); it != cs.models.end();)
        {
            if (it->second.track == id)
            {
                cs.segments.erase (it->first);   // Tracktion deletes the clips with the track
                it = cs.models.erase (it);
            }
            else
            {
                ++it;
            }
        }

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

    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        auto* t = e->track (d->track_id);

        if (t == nullptr || e->clipState.models.count (d->id) != 0)
            return ENGINE_ERR_BAD_ARG;

        e->clipState.models[d->id] = e->clipModel (*d);

        try
        {
            e->restack (*t, d->track_id, e->clipState);
        }
        catch (...)
        {
            engine::removeSegments (ed, e->clipState.segments[d->id]);
            e->clipState.segments.erase (d->id);
            e->clipState.models.erase (d->id);
            e->restack (*t, d->track_id, e->clipState);
            throw;
        }

        return ENGINE_OK;
    });
}

int engine_clip_set (engine_t* e, const engine_clip_desc_t* d)
{
    if (d == nullptr || ! engine::validClip (*d))
        return ENGINE_ERR_BAD_ARG;

    return withEdit (e, [&] (te::Edit&) -> int
    {
        auto it = e->clipState.models.find (d->id);
        auto* t = e->track (d->track_id);

        if (it == e->clipState.models.end() || t == nullptr)
            return ENGINE_ERR_BAD_ARG;

        auto& m = it->second;
        const auto oldTrack = m.track;
        m.track = d->track_id;
        m.start = d->start_sec;
        m.offset = d->offset_sec;
        m.length = d->length_sec;
        m.gainDb = juce::jlimit (-100.0f, 24.0f, d->gain_db);
        m.layer = d->layer;

        e->restack (*t, m.track, e->clipState);

        if (oldTrack != m.track)
            if (auto* ot = e->track (oldTrack))
                e->restack (*ot, oldTrack, e->clipState);

        return ENGINE_OK;
    });
}

int engine_clip_remove (engine_t* e, int64_t id)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        auto it = e->clipState.models.find (id);

        if (it == e->clipState.models.end())
            return ENGINE_ERR_BAD_ARG;

        const auto trackId = it->second.track;
        engine::removeSegments (ed, e->clipState.segments[id]);
        e->clipState.segments.erase (id);
        e->clipState.models.erase (it);

        if (auto* t = e->track (trackId))
            e->restack (*t, trackId, e->clipState);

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
        auto& dm = e->tracktionEngine->getDeviceManager().deviceManager;
        const auto open = e->openInputDevices();
        juce::Array<juce::var> audio;
        auto add = [&] (const juce::String& name, const juce::StringArray& channels)
        {
            auto obj = new juce::DynamicObject();
            obj->setProperty ("device", name);
            obj->setProperty ("channels", toVar (channels));
            obj->setProperty ("open", open.contains (name));
            audio.add (juce::var (obj));
        };

        if (dm.getCurrentAudioDeviceType() == "CoreAudio")
        {
            for (auto& d : daw::coreaudio::listInputDevices())
            {
                juce::StringArray chans;
                for (auto& c : d.channelNames)
                    chans.add (juce::String::fromUTF8 (c.c_str()));
                add (juce::String::fromUTF8 (d.name.c_str()), chans);
            }
        }
        else if (auto* dev = dm.getCurrentAudioDevice(); dev != nullptr && e->currentInputDeviceName().isNotEmpty())
        {
            add (e->currentInputDeviceName(), dev->getInputChannelNames());
        }

        juce::StringArray midi;
        for (auto& m : juce::MidiInput::getAvailableDevices())
            midi.addIfNotAlreadyThere (m.name);

        auto obj = new juce::DynamicObject();
        obj->setProperty ("audio", audio);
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
int engine_set_record_folder (engine_t* e, const char* dir)
{
    const juce::String d (juce::CharPointer_UTF8 (dir != nullptr ? dir : ""));

    if (d.isNotEmpty() && ! (juce::File::isAbsolutePath (d) && juce::File (d).isDirectory()))
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        e->behaviour->recordFolder = d.isEmpty() ? juce::File() : juce::File (d);
        return ENGINE_OK;
    });
}

int engine_record (engine_t* e, double* startSec)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        if (startSec != nullptr)
            *startSec = ed.getTransport().getPosition().inSeconds();

        if (e->recordPass)
            return ENGINE_OK;

        if (! e->behaviour->recordFolder.isDirectory())
        {
            e->setError ("no record folder");
            return ENGINE_ERR_BAD_ARG;
        }

        e->reconcileInputs();   // apply the latest arming before checking it
        bool armed = false;

        if (auto* ctx = ed.getCurrentPlaybackContext())
            for (auto* inst : ctx->getAllInputs())
                for (auto target : inst->getTargets())
                    if (inst->isRecordingEnabled (target))
                        armed = true;

        if (! armed)
        {
            e->setError ("no armed track has a ready audio input");
            return ENGINE_ERR_BAD_ARG;
        }

        auto& tr = ed.getTransport();
        tr.looping = false;   // Tracktion stops a recording whenever looping changes
        tr.record (false);

        if (! tr.isRecording())
        {
            e->setError ("recording did not start");
            return ENGINE_ERR;
        }

        e->startRecordPass();
        return ENGINE_OK;
    });
}

int engine_record_poll (engine_t* e, char* out, int32_t out_len)
{
    return onMessageThread (e, [&]() -> int
    {
        e->collectTakes();
        auto r = writeJSON (e, e->recordStateVar(), out, out_len);

        if (r == ENGINE_OK)
        {
            e->finishedTakes.clear();
            e->interrupted = false;
        }

        return r;
    });
}

int engine_play (engine_t* e)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        e->wantPlaying = true;
        ed.getTransport().play (false);
        daw::fx::rebuilt();   // starting may prepare plugins
        return ENGINE_OK;
    });
}

int engine_stop (engine_t* e)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        e->wantPlaying = false;
        e->stopRequested = e->recordPass;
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

int engine_effect_types (engine_t* e, char* out, int32_t out_len)
{
    if (out == nullptr || out_len <= 0)
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int { return writeJSON (e, daw::fx::describe(), out, out_len); });
}

int engine_list_plugins (engine_t* e, char* out, int32_t out_len)
{
    if (out == nullptr || out_len <= 0)
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int { return writeJSON (e, toVar (daw::plugins::listEffects()), out, out_len); });
}

int engine_scan_plugin (const char* format, const char* identifier, char* out, int32_t out_len)
{
    if (format == nullptr || identifier == nullptr || out == nullptr || out_len <= 0)
        return ENGINE_ERR_BAD_ARG;

    juce::initialiseNSApplication();
    juce::ScopedJuceInitialiser_GUI juceInit;   // this (main) thread is the message thread
    juce::String error;
    auto v = daw::plugins::scanOne (juce::String::fromUTF8 (format), juce::String::fromUTF8 (identifier), error);

    if (v.isVoid())
    {
        juce::String (error).copyToUTF8 (out, (size_t) out_len);
        return ENGINE_ERR;
    }

    auto text = juce::JSON::toString (v, true);

    if ((int64_t) text.getNumBytesAsUTF8() + 1 > (int64_t) out_len)
        return ENGINE_ERR_BAD_ARG;

    text.copyToUTF8 (out, (size_t) out_len);
    return ENGINE_OK;
}

int engine_set_plugins (engine_t* e, const char* json)
{
    if (json == nullptr)
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        auto v = juce::JSON::parse (juce::String::fromUTF8 (json));

        if (! v.isArray())
        {
            e->setError ("set_plugins: not a JSON array");
            return ENGINE_ERR_BAD_ARG;
        }

        auto& known = e->tracktionEngine->getPluginManager().knownPluginList;

        for (auto& item : *v.getArray())
        {
            juce::PluginDescription d;
            auto xml = juce::parseXML (item.toString());

            if (xml == nullptr || ! d.loadFromXml (*xml))
            {
                e->setError ("set_plugins: bad description");
                return ENGINE_ERR_BAD_ARG;
            }

            known.addType (d);
        }

        return ENGINE_OK;
    });
}

int engine_effect_open_window (engine_t* e, int64_t effect_id)
{
    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        for (auto* t : te::getAudioTracks (ed))
            for (auto* p : t->pluginList)
                if (daw::fx::effectId (*p) == effect_id)
                {
                    daw::fx::applyPending();
                    daw::plugins::windows().open (effect_id, *p);
                    return ENGINE_OK;
                }

        e->setError ("no effect " + std::to_string (effect_id));
        return ENGINE_ERR_BAD_ARG;
    });
}

int engine_effect_window_values (engine_t* e, char* out, int32_t out_len)
{
    if (out == nullptr || out_len <= 0)
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        daw::fx::applyPending();   // what the host asked for comes before what the window says
        auto values = daw::plugins::windows().values();

        if (auto* obj = values.getDynamicObject())
            for (auto& prop : obj->getProperties())
                daw::fx::rememberWindowValues (prop.name.toString().getLargeIntValue(), prop.value);

        return writeJSON (e, values, out, out_len);
    });
}

int engine_test_window_turn (engine_t* e, int64_t effect_id, const char* param, float value)
{
    if (param == nullptr)
        return ENGINE_ERR_BAD_ARG;

    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        for (auto* t : te::getAudioTracks (ed))
            for (auto* p : t->pluginList)
                if (daw::fx::effectId (*p) == effect_id)
                    if (auto* ext = dynamic_cast<te::ExternalPlugin*> (p))
                        if (auto* pi = ext->getAudioPluginInstance())
                        {
                            auto& ps = pi->getParameters();
                            for (int i = 0; i < ps.size(); ++i)
                                if (daw::plugins::paramKey (*ps[i], i) == juce::String::fromUTF8 (param))
                                {
                                    ps[i]->beginChangeGesture();   // as a plugin's window does
                                    ps[i]->setValueNotifyingHost (value);
                                    ps[i]->endChangeGesture();
                                    return ENGINE_OK;
                                }
                        }

        return ENGINE_ERR_BAD_ARG;
    });
}

int engine_effect_latency (engine_t* e, char* out, int32_t out_len)
{
    if (out == nullptr || out_len <= 0)
        return ENGINE_ERR_BAD_ARG;

    return withEdit (e, [&] (te::Edit& ed) -> int
    {
        auto latency = new juce::DynamicObject();
        juce::Array<juce::var> skipped;

        for (auto* t : te::getAudioTracks (ed))
            for (auto* p : t->pluginList)
                if (auto id = daw::fx::effectId (*p); id != 0)
                    latency->setProperty (juce::String (id), p->getLatencySeconds());

        for (auto id : daw::fx::lowLatency().skipped)
            skipped.add ((juce::int64) id);

        auto obj = new juce::DynamicObject();
        obj->setProperty ("latency", juce::var (latency));
        obj->setProperty ("skipped", skipped);
        obj->setProperty ("active", daw::fx::lowLatency().active);
        return writeJSON (e, juce::var (obj), out, out_len);
    });
}

int engine_effect_states (engine_t* e, char* out, int32_t out_len)
{
    if (out == nullptr || out_len <= 0)
        return ENGINE_ERR_BAD_ARG;

    return withEdit (e, [&] (te::Edit& ed) -> int { return writeJSON (e, daw::fx::pluginStates (ed), out, out_len); });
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
            auto defIn = ins[type->getDefaultDeviceIndex (true)];
            ins.removeString (daw::coreaudio::aggregateName);
            outs.removeString (daw::coreaudio::aggregateName);
            auto obj = new juce::DynamicObject();
            obj->setProperty ("type", type->getTypeName());
            obj->setProperty ("inputs", toVar (ins));
            obj->setProperty ("outputs", toVar (outs));
            obj->setProperty ("defaultInput", defIn == daw::coreaudio::aggregateName ? ins[0] : defIn);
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
        obj->setProperty ("extraInputs", juce::Array<juce::var>());
        obj->setProperty ("output", "");

        if (auto* dev = dm.getCurrentAudioDevice())
        {
            auto open = e->openInputDevices();
            obj->setProperty ("input", open[0]);
            open.remove (0);
            obj->setProperty ("extraInputs", toVar (open));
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
    if (d == nullptr || d->sample_rate < 0 || d->buffer_size < 0 || d->num_extra_inputs < 0
        || (d->num_extra_inputs > 0 && d->extra_inputs == nullptr))
        return ENGINE_ERR_BAD_ARG;

    auto str = [] (const char* s) { return s != nullptr ? juce::String::fromUTF8 (s) : juce::String(); };
    auto typeName = str (d->type), inName = str (d->input), outName = str (d->output);
    juce::StringArray extras;

    for (int i = 0; i < d->num_extra_inputs; ++i)
        extras.add (str (d->extra_inputs[i]));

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

        // Several input devices: open a private aggregate of them as the input.
        std::vector<std::string> members;
        auto addMember = [&] (const juce::String& n)
        {
            if (n.isNotEmpty() && std::find (members.begin(), members.end(), n.toStdString()) == members.end())
                members.push_back (n.toStdString());
        };
        addMember (in);

        for (auto& x : extras)
        {
            if (! ins.contains (x) || x == daw::coreaudio::aggregateName)
            {
                e->setError (("no input device \"" + x + "\"").toStdString());
                return ENGINE_ERR;
            }
            addMember (x);
        }

        const bool useAggregate = members.size() >= 2;

        if (useAggregate && type->getTypeName() != "CoreAudio")
        {
            e->setError ("recording from several input devices needs CoreAudio");
            return ENGINE_ERR;
        }

        if (useAggregate)
        {
            if (members != e->inputAggregate.members() || ! e->inputAggregate.exists())
            {
                // The open device may be the old aggregate: close it before it goes.
                if (dm.getAudioDeviceSetup().inputDeviceName == daw::coreaudio::aggregateName)
                    dm.closeAudioDevice();

                std::string err;

                if (! e->inputAggregate.build (members, err))
                {
                    e->setError (err);
                    return ENGINE_ERR;
                }

                bool seen = false;

                for (int i = 0; i < 100 && ! seen; ++i)
                {
                    type->scanForDevices();
                    seen = type->getDeviceNames (true).contains (daw::coreaudio::aggregateName);

                    if (! seen)
                        juce::Thread::sleep (10);
                }

                if (! seen)
                {
                    e->inputAggregate.destroy();
                    e->setError ("the input aggregate did not appear");
                    return ENGINE_ERR;
                }
            }

            in = daw::coreaudio::aggregateName;
        }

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

        if (! useAggregate && e->inputAggregate.exists())
        {
            e->inputAggregate.destroy();
            type->scanForDevices();
        }

        daw::fx::rebuilt();   // a new device re-prepares every plugin
        return ENGINE_OK;
    });
}

int engine_get_input_meters (engine_t* e, engine_track_meter_t* out, int32_t max, int32_t* num)
{
    if (e == nullptr || num == nullptr || (max > 0 && out == nullptr))
        return ENGINE_ERR_BAD_ARG;

    // Take every channel once (tracks may share one), then hand them out.
    std::array<float, InputPeakTap::maxChannels> peaks {};
    const int nch = e->inputTap.numChannels.load (std::memory_order_relaxed);

    for (int ch = 0; ch < nch; ++ch)
        peaks[(size_t) ch] = e->inputTap.take (ch);

    const int n = std::min (e->inputMeterMap.size.load (std::memory_order_acquire), max);
    int count = 0;

    for (int i = 0; i < n; ++i)
    {
        auto& en = e->inputMeterMap.entries[(size_t) i];
        auto& m = out[count];
        m = {};
        m.track_id = en.trackId.load (std::memory_order_relaxed);
        m.num_channels = juce::jlimit (0, ENGINE_MAX_TRACK_METER_CHANNELS, en.count.load (std::memory_order_relaxed));

        for (int k = 0; k < m.num_channels; ++k)
        {
            const int ch = en.ch[(size_t) k].load (std::memory_order_relaxed);
            const float g = ch >= 0 && ch < nch ? peaks[(size_t) ch] : 0.0f;
            m.peak_db[k] = g > 0.0f ? juce::Decibels::gainToDecibels (g, -100.0f) : -100.0f;
        }

        ++count;
    }

    *num = count;
    return ENGINE_OK;
}

int engine_set_track_input_gain (engine_t* e, int64_t track_id, float gain)
{
    if (! std::isfinite (gain))
        return ENGINE_ERR_BAD_ARG;

    return onMessageThread (e, [&]() -> int
    {
        auto it = e->wantedInputs.find (track_id);

        if (it == e->wantedInputs.end() || it->second.kind != ENGINE_INPUT_AUDIO)
        {
            e->setError ("track has no audio input");
            return ENGINE_ERR_BAD_ARG;
        }

        auto& w = it->second;

        if (! daw::coreaudio::setInputGain (w.device.toStdString(), w.first, w.count, gain))
        {
            e->setError ((w.device + " has no input gain the daw can set").toStdString());
            return ENGINE_ERR_BAD_ARG;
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

int engine_detect_tempo (engine_t* e, const char* path, double offset_sec, double length_sec,
                         int32_t beats_per_bar, double hint_bpm, engine_tempo_t* out)
{
    if (e == nullptr || path == nullptr || out == nullptr || ! std::isfinite (offset_sec)
        || ! (length_sec > 0) || beats_per_bar < 1 || ! (hint_bpm == 0 || (hint_bpm >= 20 && hint_bpm <= 400)))
        return ENGINE_ERR_BAD_ARG;

    const juce::File file (juce::String::fromUTF8 (path));

    try
    {
        std::unique_ptr<juce::AudioFormatReader> reader (e->formats.createReaderFor (file));

        if (reader == nullptr)
        {
            e->setError ("cannot read " + file.getFullPathName().toStdString());
            return ENGINE_ERR;
        }

        std::string err;
        auto r = daw::tempo::detect (*reader, offset_sec, length_sec, beats_per_bar, hint_bpm, err);

        if (! r)
        {
            e->setError (err);
            return ENGINE_ERR;
        }

        *out = { r->bpm, r->firstBeat, r->downbeat, r->confidence, { 0, 0 } };
        for (size_t i = 0; i < r->alternatives.size() && i < 2; ++i)
            out->alternatives[i] = r->alternatives[i];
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
    return engine_get_peaks_from (e, path, 0, samples_per_bin, out, max_bins, out_num_channels);
}

int engine_get_peaks_from (engine_t* e, const char* path, int64_t start_frame, int32_t samples_per_bin,
                           float* out, int32_t max_bins, int32_t* out_num_channels)
{
    if (e == nullptr || path == nullptr || out == nullptr || max_bins <= 0 || samples_per_bin <= 0 || start_frame < 0)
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
        const auto total = juce::jmax<juce::int64> (0, reader->lengthInSamples - start_frame);
        const int numBins = (int) juce::jmin<juce::int64> (max_bins, (total + samples_per_bin - 1) / samples_per_bin);
        constexpr int chunkBins = 64;

        juce::AudioBuffer<float> buf (numCh, samples_per_bin * chunkBins);

        for (int bin0 = 0; bin0 < numBins; bin0 += chunkBins)
        {
            const int bins = juce::jmin (chunkBins, numBins - bin0);
            const auto start = (juce::int64) bin0 * samples_per_bin;
            const int len = (int) juce::jmin<juce::int64> ((juce::int64) bins * samples_per_bin, total - start);

            buf.clear();
            reader->read (&buf, 0, len, start_frame + start, true, numCh > 1);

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
