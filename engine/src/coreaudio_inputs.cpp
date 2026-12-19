// See coreaudio_inputs.h.
#include "coreaudio_inputs.h"

#include <CoreAudio/CoreAudio.h>
#include <CoreFoundation/CoreFoundation.h>

#include <algorithm>
#include <memory>

namespace daw::coreaudio
{
namespace
{
std::string toString (CFStringRef s)
{
    if (s == nullptr)
        return {};

    char buf[512];

    if (CFStringGetCString (s, buf, sizeof (buf), kCFStringEncodingUTF8))
        return buf;

    return {};
}

std::string stringProperty (AudioObjectID obj, AudioObjectPropertySelector sel,
                            AudioObjectPropertyScope scope = kAudioObjectPropertyScopeGlobal,
                            AudioObjectPropertyElement element = kAudioObjectPropertyElementMain)
{
    AudioObjectPropertyAddress addr { sel, scope, element };

    if (! AudioObjectHasProperty (obj, &addr))
        return {};

    CFStringRef s = nullptr;
    UInt32 size = sizeof (s);

    if (AudioObjectGetPropertyData (obj, &addr, 0, nullptr, &size, &s) != noErr || s == nullptr)
        return {};

    auto out = toString (s);
    CFRelease (s);
    return out;
}

std::vector<AudioObjectID> allDevices()
{
    AudioObjectPropertyAddress addr { kAudioHardwarePropertyDevices, kAudioObjectPropertyScopeGlobal,
                                      kAudioObjectPropertyElementMain };
    UInt32 size = 0;

    if (AudioObjectGetPropertyDataSize (kAudioObjectSystemObject, &addr, 0, nullptr, &size) != noErr)
        return {};

    std::vector<AudioObjectID> ids (size / sizeof (AudioObjectID));

    if (AudioObjectGetPropertyData (kAudioObjectSystemObject, &addr, 0, nullptr, &size, ids.data()) != noErr)
        return {};

    ids.resize (size / sizeof (AudioObjectID));
    return ids;
}

int inputChannels (AudioObjectID dev)
{
    AudioObjectPropertyAddress addr { kAudioDevicePropertyStreamConfiguration, kAudioObjectPropertyScopeInput,
                                      kAudioObjectPropertyElementMain };
    UInt32 size = 0;

    if (AudioObjectGetPropertyDataSize (dev, &addr, 0, nullptr, &size) != noErr || size == 0)
        return 0;

    std::unique_ptr<char[]> buf (new char[size]);
    auto* list = reinterpret_cast<AudioBufferList*> (buf.get());

    if (AudioObjectGetPropertyData (dev, &addr, 0, nullptr, &size, list) != noErr)
        return 0;

    int n = 0;

    for (UInt32 i = 0; i < list->mNumberBuffers; ++i)
        n += (int) list->mBuffers[i].mNumberChannels;

    return n;
}

std::string deviceName (AudioObjectID dev)  { return stringProperty (dev, kAudioDevicePropertyDeviceNameCFString); }

bool hidden (const std::string& name)
{
    return name == aggregateName || name.rfind ("_JucePrivateAggregateDevice_", 0) == 0;
}

AudioObjectID findDevice (const std::string& name)
{
    for (auto id : allDevices())
        if (deviceName (id) == name)
            return id;

    return 0;
}
} // namespace

std::vector<InputDevice> listInputDevices()
{
    std::vector<InputDevice> out;

    for (auto id : allDevices())
    {
        const auto n = inputChannels (id);
        auto name = deviceName (id);

        if (n <= 0 || name.empty() || hidden (name))
            continue;

        InputDevice d { name, {} };

        for (int ch = 0; ch < n; ++ch)
        {
            auto cn = stringProperty (id, kAudioObjectPropertyElementName, kAudioObjectPropertyScopeInput,
                                      (AudioObjectPropertyElement) (ch + 1));
            d.channelNames.push_back (cn.empty() ? "Input " + std::to_string (ch + 1) : cn);
        }

        out.push_back (std::move (d));
    }

    return out;
}

bool InputAggregate::build (const std::vector<std::string>& memberNames, std::string& error)
{
    if (exists() && memberNames == names)
        return true;

    destroy();

    if (memberNames.size() < 2)
    {
        error = "an input aggregate needs at least two devices";
        return false;
    }

    std::vector<std::string> uids;
    std::vector<int> chans;

    for (auto& n : memberNames)
    {
        const auto dev = findDevice (n);
        const auto uid = dev != 0 ? stringProperty (dev, kAudioDevicePropertyDeviceUID) : std::string();

        if (uid.empty())
        {
            error = "no input device \"" + n + "\"";
            return false;
        }

        uids.push_back (uid);
        chans.push_back (inputChannels (dev));
    }

    auto cfstr = [] (const std::string& s) { return CFStringCreateWithCString (nullptr, s.c_str(), kCFStringEncodingUTF8); };
    auto subs = CFArrayCreateMutable (nullptr, 0, &kCFTypeArrayCallBacks);

    for (size_t i = 0; i < uids.size(); ++i)
    {
        auto sub = CFDictionaryCreateMutable (nullptr, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
        auto uid = cfstr (uids[i]);
        int drift = i == 0 ? 0 : 1;   // JUCE re-clocks to the output anyway; this keeps the aggregate valid alone
        auto driftNum = CFNumberCreate (nullptr, kCFNumberIntType, &drift);
        CFDictionarySetValue (sub, CFSTR (kAudioSubDeviceUIDKey), uid);
        CFDictionarySetValue (sub, CFSTR (kAudioSubDeviceDriftCompensationKey), driftNum);
        CFArrayAppendValue (subs, sub);
        CFRelease (driftNum);
        CFRelease (uid);
        CFRelease (sub);
    }

    // A fresh UID each time: CoreAudio refuses to reuse one within a process run.
    auto uuid = CFUUIDCreate (nullptr);
    auto uuidStr = CFUUIDCreateString (nullptr, uuid);
    auto aggUid = CFStringCreateWithFormat (nullptr, nullptr, CFSTR ("daw.inputs.%@"), uuidStr);
    auto name = cfstr (aggregateName);
    auto clock = cfstr (uids[0]);
    int isPrivate = 1;
    auto privateNum = CFNumberCreate (nullptr, kCFNumberIntType, &isPrivate);

    auto desc = CFDictionaryCreateMutable (nullptr, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
    CFDictionarySetValue (desc, CFSTR (kAudioAggregateDeviceNameKey), name);
    CFDictionarySetValue (desc, CFSTR (kAudioAggregateDeviceUIDKey), aggUid);
    CFDictionarySetValue (desc, CFSTR (kAudioAggregateDeviceIsPrivateKey), privateNum);
    CFDictionarySetValue (desc, CFSTR (kAudioAggregateDeviceSubDeviceListKey), subs);
    CFDictionarySetValue (desc, CFSTR (kAudioAggregateDeviceMainSubDeviceKey), clock);
    CFDictionarySetValue (desc, CFSTR (kAudioAggregateDeviceClockDeviceKey), clock);

    AudioObjectID newId = 0;
    const auto status = AudioHardwareCreateAggregateDevice (desc, &newId);

    CFRelease (desc);
    CFRelease (privateNum);
    CFRelease (clock);
    CFRelease (name);
    CFRelease (aggUid);
    CFRelease (uuidStr);
    CFRelease (uuid);
    CFRelease (subs);

    if (status != noErr || newId == 0)
    {
        error = "could not create the input aggregate (CoreAudio error " + std::to_string ((int) status) + ")";
        return false;
    }

    id = newId;
    names = memberNames;
    counts = chans;
    offsets.clear();
    int at = 0;

    for (auto c : chans)
    {
        offsets.push_back (at);
        at += c;
    }

    return true;
}

void InputAggregate::destroy()
{
    if (id != 0)
        AudioHardwareDestroyAggregateDevice (id);

    id = 0;
    names.clear();
    offsets.clear();
    counts.clear();
}

int InputAggregate::offsetOf (const std::string& member) const
{
    auto it = std::find (names.begin(), names.end(), member);
    return it == names.end() ? -1 : offsets[(size_t) (it - names.begin())];
}

int InputAggregate::channelsOf (const std::string& member) const
{
    auto it = std::find (names.begin(), names.end(), member);
    return it == names.end() ? 0 : counts[(size_t) (it - names.begin())];
}

namespace
{
AudioObjectPropertyAddress volumeAddress (UInt32 element)
{
    return { kAudioDevicePropertyVolumeScalar, kAudioDevicePropertyScopeInput, element };
}

bool settableVolume (AudioObjectID dev, UInt32 element)
{
    auto a = volumeAddress (element);
    Boolean settable = false;
    return AudioObjectHasProperty (dev, &a)
        && AudioObjectIsPropertySettable (dev, &a, &settable) == noErr && settable;
}

// The volume elements that control channels [first, first + count).
std::vector<UInt32> gainElements (AudioObjectID dev, int first, int count)
{
    std::vector<UInt32> els;

    for (int c = first; c < first + count; ++c)
        if (settableVolume (dev, (UInt32) c + 1))   // channel elements are 1-based
            els.push_back ((UInt32) c + 1);

    if ((int) els.size() == count && count > 0)
        return els;

    if (settableVolume (dev, kAudioObjectPropertyElementMain))
        return { kAudioObjectPropertyElementMain };

    return {};
}
} // namespace

std::optional<float> inputGain (const std::string& device, int first, int count)
{
    const auto dev = findDevice (device);
    const auto els = dev != 0 ? gainElements (dev, first, count) : std::vector<UInt32>();

    if (els.empty())
        return std::nullopt;

    float sum = 0;

    for (auto el : els)
    {
        auto a = volumeAddress (el);
        Float32 v = 0;
        UInt32 size = sizeof (v);

        if (AudioObjectGetPropertyData (dev, &a, 0, nullptr, &size, &v) != noErr)
            return std::nullopt;

        sum += v;
    }

    return sum / (float) els.size();
}

bool setInputGain (const std::string& device, int first, int count, float value)
{
    const auto dev = findDevice (device);
    const auto els = dev != 0 ? gainElements (dev, first, count) : std::vector<UInt32>();

    if (els.empty())
        return false;

    Float32 v = std::clamp (value, 0.0f, 1.0f);

    for (auto el : els)
    {
        auto a = volumeAddress (el);

        if (AudioObjectSetPropertyData (dev, &a, 0, nullptr, sizeof (v), &v) != noErr)
            return false;
    }

    return true;
}
} // namespace daw::coreaudio
