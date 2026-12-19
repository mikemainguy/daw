// Track effects chains (iss-adsvbwr). Included by engine_c_api.cpp only.
//
// A track's effects are Tracktion built-in plugins placed before its volume/pan
// plugin, so live input (when monitored) and clips both play through them, while
// recordings take the input before the track's plugins: takes stay dry
// (que-g5g9y5t). The chain is described declaratively as JSON and reconciled:
// effects keep their identity (and DSP state) by id, so changing a parameter or
// bypass never rebuilds the audio graph.
//
// The catalogue below is the only place that knows Tracktion's parameter names.
// Each parameter is exposed in friendly units and converted to the plugin's own.
// Message thread only.
#pragma once

#include <functional>
#include <stdexcept>
#include <string>
#include <vector>

namespace daw::fx
{
namespace te = tracktion;

struct Param
{
    const char* id;      // ours, stable: saved in projects
    const char* name;
    float min, max, def;
    const char* unit;    // "", "dB", "ms", "Hz", "%"
    const char* native;  // the plugin's automatable parameter ID, or its state property
    bool isState = false;                                   // a state property, not an automatable parameter
    std::function<float (float)> toNative = [] (float v) { return v; };
};

struct Type
{
    const char* type;    // ours, stable
    const char* name;
    const char* xmlType; // Tracktion's
    std::vector<Param> params;
};

inline float pctToUnit (float v)  { return v / 100.0f; }

inline const std::vector<Type>& catalogue()
{
    static const std::vector<Type> types = {
        { "reverb", "Reverb", te::ReverbPlugin::xmlTypeName, {
            { "room",    "Room size", 0, 100, 30, "%", "room size", false, pctToUnit },
            { "damping", "Damping",   0, 100, 50, "%", "damping",   false, pctToUnit },
            { "wet",     "Wet",       0, 100, 33, "%", "wet level", false, pctToUnit },
            { "dry",     "Dry",       0, 100, 50, "%", "dry level", false, pctToUnit },
            { "width",   "Width",     0, 100, 100, "%", "width",    false, pctToUnit },
        } },
        { "delay", "Delay", te::DelayPlugin::xmlTypeName, {
            // Longer times grow the delay line on the audio thread once (iss: see effects RT note).
            { "time",     "Time",     1, 2000, 300, "ms", "length", true },
            { "feedback", "Feedback", -30, 0, -6, "dB", "feedback" },
            { "mix",      "Mix",      0, 100, 30, "%", "mix proportion", false, pctToUnit },
        } },
        { "compressor", "Compressor", te::CompressorPlugin::xmlTypeName, {
            { "threshold", "Threshold", -40, 0, -12, "dB", "threshold", false,
              [] (float db) { return juce::Decibels::decibelsToGain (db); } },
            // Tracktion stores 1/ratio.
            { "ratio",   "Ratio",   1.05f, 20, 4, ":1", "ratio", false, [] (float r) { return 1.0f / r; } },
            { "attack",  "Attack",  0.3f, 200, 10, "ms", "attack" },
            { "release", "Release", 10, 300, 100, "ms", "release" },
            { "output",  "Output",  -10, 24, 0, "dB", "output gain" },
        } },
        { "eq", "EQ (4 band)", te::EqualiserPlugin::xmlTypeName, {
            { "lowFreq",  "Low freq",   20, 20000, 80,   "Hz", "Low-pass freq" },
            { "lowGain",  "Low gain",  -20, 20, 0,       "dB", "Low-pass gain" },
            { "lowQ",     "Low Q",      0.1f, 4, 0.5f,   "",   "Low-pass Q" },
            { "mid1Freq", "Mid 1 freq", 20, 20000, 1000, "Hz", "Mid freq 1" },
            { "mid1Gain", "Mid 1 gain", -20, 20, 0,      "dB", "Mid gain 1" },
            { "mid1Q",    "Mid 1 Q",    0.1f, 4, 0.5f,   "",   "Mid Q 1" },
            { "mid2Freq", "Mid 2 freq", 20, 20000, 4000, "Hz", "Mid freq 2" },
            { "mid2Gain", "Mid 2 gain", -20, 20, 0,      "dB", "Mid gain 2" },
            { "mid2Q",    "Mid 2 Q",    0.1f, 4, 0.5f,   "",   "Mid Q 2" },
            { "highFreq", "High freq",  20, 20000, 12000, "Hz", "High-pass freq" },
            { "highGain", "High gain",  -20, 20, 0,      "dB", "High-pass gain" },
            { "highQ",    "High Q",     0.1f, 4, 0.5f,   "",   "High-pass Q" },
        } },
        { "chorus", "Chorus", te::ChorusPlugin::xmlTypeName, {
            // A deeper chorus grows its delay line on the audio thread once.
            { "depth", "Depth", 0.5f, 10, 3, "ms", "depthMs", true },
            { "rate",  "Rate",  0.1f, 10, 1, "Hz", "speedHz", true },
            { "width", "Width", 0, 100, 50, "%", "width", true, pctToUnit },
            { "mix",   "Mix",   0, 100, 50, "%", "mixProportion", true, pctToUnit },
        } },
    };
    return types;
}

inline const Type* findType (const juce::String& type)
{
    for (auto& t : catalogue())
        if (type == t.type)
            return &t;
    return nullptr;
}

inline juce::var describe()
{
    juce::Array<juce::var> out;

    for (auto& t : catalogue())
    {
        auto obj = new juce::DynamicObject();
        obj->setProperty ("type", t.type);
        obj->setProperty ("name", t.name);
        juce::Array<juce::var> params;

        for (auto& p : t.params)
        {
            auto po = new juce::DynamicObject();
            po->setProperty ("id", p.id);
            po->setProperty ("name", p.name);
            po->setProperty ("min", p.min);
            po->setProperty ("max", p.max);
            po->setProperty ("default", p.def);
            po->setProperty ("unit", p.unit);
            params.add (juce::var (po));
        }

        obj->setProperty ("params", params);
        out.add (juce::var (obj));
    }

    return out;
}

// One effect as described by the host.
struct Wanted
{
    int64_t id = 0;
    const Type* type = nullptr;
    bool bypass = false;
    std::vector<float> values;   // per catalogue param, friendly units, clamped
};

// Parses [{"id":5,"type":"reverb","bypass":false,"params":{"room":40}}, ..].
// Unknown parameters are ignored; missing ones take their default.
inline std::vector<Wanted> parse (const char* json)
{
    std::vector<Wanted> out;

    if (json == nullptr || *json == 0)
        return out;

    auto v = juce::JSON::parse (juce::String::fromUTF8 (json));

    if (! v.isArray())
        throw std::invalid_argument ("effects: not a JSON array");

    for (auto& item : *v.getArray())
    {
        Wanted w;
        w.id = (int64_t) item["id"];
        w.type = findType (item["type"].toString());

        if (w.id <= 0 || w.type == nullptr)
            throw std::invalid_argument (("effects: bad effect " + juce::JSON::toString (item, true)).toStdString());

        for (auto& o : out)
            if (o.id == w.id)
                throw std::invalid_argument ("effects: duplicate id");

        w.bypass = (bool) item["bypass"];
        auto params = item["params"];

        for (auto& p : w.type->params)
        {
            auto pv = params[p.id];
            float val = pv.isVoid() ? p.def : (float) (double) pv;
            w.values.push_back (std::isfinite (val) ? juce::jlimit (p.min, p.max, val) : p.def);
        }

        out.push_back (std::move (w));
    }

    return out;
}

inline const juce::Identifier& idProp()
{
    static const juce::Identifier id ("dawEffectId");
    return id;
}

inline int64_t effectId (te::Plugin& p)  { return (int64_t) p.state.getProperty (idProp(), 0); }

inline void setValue (te::Plugin& plugin, const Param& p, float friendly)
{
    const float v = p.toNative (friendly);

    if (p.isState)
    {
        const juce::Identifier prop (p.native);

        if ((float) plugin.state.getProperty (prop) != v)
            plugin.state.setProperty (prop, v, nullptr);
        return;
    }

    if (auto ap = plugin.getAutomatableParameterByID (p.native))
    {
        if (ap->getCurrentValue() != v)
            ap->setParameter (v, juce::sendNotificationSync);
        return;
    }

    throw std::runtime_error (std::string ("effects: no parameter \"") + p.native + "\"");
}

// Our effects on a track, in list order.
inline std::vector<te::Plugin*> current (te::AudioTrack& t)
{
    std::vector<te::Plugin*> out;

    for (auto* p : t.pluginList)
        if (effectId (*p) != 0)
            out.push_back (p);

    return out;
}

// Makes the track's effects match `wanted`, keeping existing ones by id and type.
// Returns true if the plugin list changed shape (a graph rebuild), false if only
// values or bypass changed.
inline bool apply (te::AudioTrack& t, const std::vector<Wanted>& wanted)
{
    bool reshaped = false;
    auto have = current (t);

    // 1. Remove what is gone (or changed type).
    for (auto* p : have)
    {
        auto it = std::find_if (wanted.begin(), wanted.end(), [&] (auto& w) { return w.id == effectId (*p); });

        if (it == wanted.end() || p->getPluginType() != juce::String (it->type->xmlType))
        {
            p->deleteFromParent();
            reshaped = true;
        }
    }

    // 2. Create, place and set, in order, all before the volume plugin.
    for (size_t i = 0; i < wanted.size(); ++i)
    {
        auto& w = wanted[i];
        te::Plugin::Ptr plugin;

        for (auto* p : current (t))
            if (effectId (*p) == w.id)
                plugin = p;

        // Effects lead the list (Tracktion's volume/pan, meter and our tap follow),
        // and wanted[0..i-1] are already at 0..i-1, so this one belongs at i.
        const int index = (int) i;

        if (plugin == nullptr)
        {
            plugin = t.edit.getPluginCache().createNewPlugin (w.type->xmlType, {});

            if (plugin == nullptr)
                throw std::runtime_error (std::string ("effects: could not create ") + w.type->name);

            plugin->state.setProperty (idProp(), (juce::int64) w.id, nullptr);

            // Values before insertion, so the plugin initialises with them (delay line sizes).
            for (size_t k = 0; k < w.type->params.size(); ++k)
                setValue (*plugin, w.type->params[k], w.values[k]);

            t.pluginList.insertPlugin (plugin, index, nullptr);
            reshaped = true;
        }
        else if (auto from = t.pluginList.state.indexOf (plugin->state); from != index)
        {
            t.pluginList.state.moveChild (from, index, nullptr);
            reshaped = true;
        }

        for (size_t k = 0; k < w.type->params.size(); ++k)
            setValue (*plugin, w.type->params[k], w.values[k]);

        if (plugin->isEnabled() == w.bypass)
            plugin->setEnabled (! w.bypass);
    }

    if (reshaped)
        t.edit.restartPlayback();

    return reshaped;
}
} // namespace daw::fx
