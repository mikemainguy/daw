// CoreAudio helpers for recording from several input devices at once (iss-qtpdqnd).
//
// JUCE opens one input device next to the output device, and already plays them
// through its own private aggregate with the output as clock and drift correction
// on the rest. When it is given an aggregate as the input, it adds that
// aggregate's sub-devices one by one. So to record from several devices, we build
// a private aggregate of just those input devices, open it as JUCE's input, and
// let JUCE handle clocking. The input channels then appear in member order: a
// member's channels start after the channels of the members before it.
//
// Plain CoreAudio, no JUCE: message thread only.
#pragma once

#include <string>
#include <optional>
#include <vector>

namespace daw::coreaudio
{
// Name of our private aggregate; hidden from every device list we report.
inline constexpr const char* aggregateName = "DAW Inputs (private)";

struct InputDevice
{
    std::string name;                       // as JUCE names it (kAudioDevicePropertyDeviceNameCFString)
    std::vector<std::string> channelNames;  // "Input N" where the driver gives none
};

// Every device with input channels, in system order, except aggregates named
// aggregateName (ours) or JUCE's private ones.
std::vector<InputDevice> listInputDevices();

// The device's own input gain, 0..1 (the Input slider in System Settings), for
// channels [first, first + count) (0-based): their per-channel gains (averaged)
// where the device has them, else its master gain; nullopt when the device has
// neither or is not found (dec-n5ev2dd).
std::optional<float> inputGain (const std::string& device, int first, int count);

// Sets that gain; false when the device has none.
bool setInputGain (const std::string& device, int first, int count, float value);

// A private aggregate of input devices. Destroyed with the object; CoreAudio
// also drops private aggregates when the process exits.
class InputAggregate
{
public:
    InputAggregate() = default;
    ~InputAggregate() { destroy(); }
    InputAggregate (const InputAggregate&) = delete;
    InputAggregate& operator= (const InputAggregate&) = delete;

    // (Re)builds the aggregate from the named devices, in that order. Reuses the
    // existing one when the members are unchanged. On failure nothing is left built.
    bool build (const std::vector<std::string>& memberNames, std::string& error);
    void destroy();

    bool exists() const                              { return id != 0; }
    const std::vector<std::string>& members() const  { return names; }

    // First input channel of a member within the aggregate, and its channel
    // count; -1 and 0 when the device is not a member.
    int offsetOf (const std::string& member) const;
    int channelsOf (const std::string& member) const;

private:
    unsigned int id = 0;   // AudioObjectID
    std::vector<std::string> names;
    std::vector<int> offsets, counts;
};
} // namespace daw::coreaudio
