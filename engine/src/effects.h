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
// Hosted AU effects (iss-hm0wkg6) use type "plugin:<JUCE identifier string>",
// resolved through the plugin manager's known list (engine_set_plugins). Their
// params are keyed by the plugin's own parameter ids, values normalised 0..1;
// "state" is the plugin's opaque state (base64), restored before the params.
// Message thread only.
#pragma once

#include "plugins.h"

#include <functional>
#include <map>
#include <set>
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
    const Type* type = nullptr;  // a built-in, or
    std::unique_ptr<juce::PluginDescription> plugin;  // a hosted plugin
    bool bypass = false;
    std::vector<float> values;   // built-in: per catalogue param, friendly units, clamped
    std::vector<std::pair<juce::String, float>> pluginValues;  // plugin: id -> 0..1
    juce::String state;          // plugin: base64 state, or empty
};

inline const juce::String pluginPrefix = "plugin:";

// Parses [{"id":5,"type":"reverb","bypass":false,"params":{"room":40}}, ..].
// Unknown parameters are ignored; missing ones take their default.
inline std::vector<Wanted> parse (const char* json, te::Engine& engine)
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
        const auto type = item["type"].toString();

        if (type.startsWith (pluginPrefix))
            w.plugin = engine.getPluginManager().knownPluginList.getTypeForIdentifierString (type.substring (pluginPrefix.length()));
        else
            w.type = findType (type);

        if (w.id <= 0 || (w.type == nullptr && w.plugin == nullptr))
            throw std::invalid_argument (("effects: bad effect (unknown type, or a plugin not scanned) "
                                          + juce::JSON::toString (item, true)).toStdString());

        for (auto& o : out)
            if (o.id == w.id)
                throw std::invalid_argument ("effects: duplicate id");

        w.bypass = (bool) item["bypass"];
        auto params = item["params"];

        if (w.plugin != nullptr)
        {
            w.state = item["state"].toString();

            if (auto* po = params.getDynamicObject())
                for (auto& kv : po->getProperties())
                    if (auto v = (float) (double) kv.value; std::isfinite (v))
                        w.pluginValues.emplace_back (kv.name.toString(), juce::jlimit (0.0f, 1.0f, v));

            out.push_back (std::move (w));
            continue;
        }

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

using PluginValues = std::vector<std::pair<juce::String, float>>;

// When each plugin parameter was last touched in the plugin's own window. A
// knob turned there comes wrapped in a gesture (AU's begin/end parameter change
// gesture events, which JUCE and Tracktion pass on); a plugin resetting itself
// when it is prepared does not. So a value the plugin changed is the user's only
// if its parameter had a gesture lately. Message thread only.
struct GestureLog final : te::AutomatableParameter::Listener
{
    void curveHasChanged (te::AutomatableParameter&) override {}
    void parameterChangeGestureBegin (te::AutomatableParameter& p) override { touched[&p] = { true, now() }; }
    void parameterChangeGestureEnd (te::AutomatableParameter& p) override   { touched[&p] = { false, now() }; }

    // Touched in the last two seconds, or being touched now.
    bool recent (const te::AutomatableParameter& p) const
    {
        auto it = touched.find (&p);
        return it != touched.end() && (it->second.first || now() - it->second.second < 2000);
    }

    static juce::uint32 now() { return juce::Time::getMillisecondCounter(); }

    // Keys are only compared, never followed: a parameter gone stays here harmlessly.
    std::map<const te::AutomatableParameter*, std::pair<bool, juce::uint32>> touched;
};

// Never destroyed: parameters that outlive everything else still point at it.
inline GestureLog& gestures() { static auto* g = new GestureLog(); return *g; }

// Tracktion keeps its own copy of each parameter (and pushes it to the plugin
// when playback is wired up), so values go through Tracktion's parameter: its
// id is the JUCE parameter's paramID if it has one, else its index.
// force (a re-send after something may have re-prepared the plugin): repair a
// parameter the plugin reset, but keep one the user is turning in the plugin's
// window (a recent gesture on it; see GestureLog): that value is adopted into
// values.
inline void setInstanceValues (te::ExternalPlugin& ext, juce::AudioPluginInstance& pi, PluginValues& values,
                               bool force = false)
{
    auto& ps = pi.getParameters();

    for (auto& [key, v] : values)
        for (int i = 0; i < ps.size(); ++i)
        {
            if (plugins::paramKey (*ps[i], i) != key)
                continue;

            juce::String teId (i);
            if (auto* withId = dynamic_cast<juce::AudioProcessorParameterWithID*> (ps[i]))
                teId = withId->paramID;

            if (auto ap = ext.getAutomatableParameterByID (teId))
            {
                ap->addListener (&gestures());   // once: ListenerList ignores repeats
                const bool differs = std::abs (ap->getCurrentValue() - v) > 1.0e-6f;

                if (force && differs && gestures().recent (*ap))
                    v = ap->getCurrentValue();   // being turned in its window: keep that
                else if (differs)
                    ap->setParameter (v, juce::sendNotificationSync);
                else if (force)
                    ps[i]->setValue (v);   // the plugin may have reset under an unchanged cache
            }
            else if (std::abs (ps[i]->getValue() - v) > 1.0e-6f)
                ps[i]->setValueNotifyingHost (v);   // not automatable in Tracktion
            break;
        }
}

// The host's values for each plugin effect. Tracktion creates a plugin's
// instance on its own schedule (a new one starts from its saved state with its
// defaults), and every prepare for playback (after a build, a chain reshape, a
// device change) reinitialises an AU, which some (AULowpass) answer by resetting
// their parameters while JUCE's cached values still show the old ones. So for a
// while after anything that may re-prepare plugins (rebuilt()), applyPending
// sends every value again whatever the cache says. Entries go when their
// effect is removed.
struct Pending
{
    te::Plugin::Ptr plugin;
    PluginValues values;
    juce::AudioPluginInstance* appliedTo = nullptr;   // the instance that has them
};

// Until when applyPending re-sends every value (see rebuilt()).
inline juce::uint32& forceUntil()
{
    static juce::uint32 t = 0;
    return t;
}

// Something may re-prepare plugins: re-send their values for the next second.
// Low-latency monitoring (iss-frach61): while a track plays its live input,
// effects that add more than a limit are skipped (taken out of the graph, with
// every bypassed effect: Tracktion delays every track to the slowest plugin, the
// live input included). The engine decides which (engine::updateLowLatency);
// apply() keeps them off until then.
struct LowLatencyState
{
    bool active = false;               // removing bypassed plugins from the graph
    std::set<int64_t> skipped;         // effects switched off for it
    std::map<int64_t, bool> bypassed;  // what the host asked, by effect
};

inline LowLatencyState& lowLatency() { static LowLatencyState s; return s; }

inline bool wantEnabled (int64_t id)
{
    auto& ll = lowLatency();
    auto it = ll.bypassed.find (id);
    return ! (it != ll.bypassed.end() && it->second) && ll.skipped.count (id) == 0;
}

inline void rebuilt() { forceUntil() = juce::Time::getMillisecondCounter() + 1000; }

inline std::vector<Pending>& pending()
{
    static std::vector<Pending> p;
    return p;
}

// Forgets the plugins of an edit about to be destroyed (they must not outlive it).
inline void forgetEdit (te::Edit& edit)
{
    auto& list = pending();
    list.erase (std::remove_if (list.begin(), list.end(), [&] (auto& p) { return &p.plugin->edit == &edit; }), list.end());
}

inline void applyPending()
{
    auto& list = pending();

    for (auto it = list.begin(); it != list.end();)
    {
        auto* ext = dynamic_cast<te::ExternalPlugin*> (it->plugin.get());
        auto* pi = ext != nullptr ? ext->getAudioPluginInstance() : nullptr;

        if (! it->plugin->state.isAChildOf (it->plugin->edit.state))
        {
            it = list.erase (it);           // the effect (or its track) was removed
            continue;
        }

        const bool force = juce::Time::getMillisecondCounter() < forceUntil();

        if (pi != nullptr && pi != it->appliedTo)
        {
            setInstanceValues (*ext, *pi, it->values);   // a new instance: all of the host's values
            it->appliedTo = pi;
        }
        else if (pi != nullptr && force)
            setInstanceValues (*ext, *pi, it->values, true);

        ++it;
    }
}

// Sets a hosted plugin's parameters now if it has an instance, and on any
// instance it gets later. Only values the host changed are sent: a parameter
// the user is turning in the plugin's own window is left alone (comparing with
// the plugin's live value instead would snap that knob back to the host's last
// reading whenever anything on the track changed, so the window and the host
// took turns). A new instance gets every value.
inline void setPluginValues (te::Plugin& plugin, const Wanted& w)
{
    auto* ext = dynamic_cast<te::ExternalPlugin*> (&plugin);
    auto* pi = ext != nullptr ? ext->getAudioPluginInstance() : nullptr;
    auto& list = pending();
    auto it = std::find_if (list.begin(), list.end(), [&] (auto& p) { return p.plugin.get() == &plugin; });
    const bool fresh = it == list.end();

    if (fresh)
    {
        list.push_back ({ &plugin, {} });
        it = std::prev (list.end());
    }

    PluginValues changed;

    for (auto& kv : w.pluginValues)
    {
        auto old = std::find_if (it->values.begin(), it->values.end(), [&] (auto& o) { return o.first == kv.first; });
        if (old == it->values.end() || std::abs (old->second - kv.second) > 1.0e-6f)
            changed.push_back (kv);
    }

    const bool newInstance = fresh || pi != it->appliedTo;
    it->values = w.pluginValues;
    it->appliedTo = pi;

    if (pi != nullptr)
    {
        auto send = newInstance ? w.pluginValues : changed;
        setInstanceValues (*ext, *pi, send);
    }
}

// The values a plugin's own window shows: they become the host's own, so the
// edit the session records from them sends nothing back to the plugin.
inline void rememberWindowValues (int64_t effect, const juce::var& values)
{
    auto* obj = values.getDynamicObject();
    if (obj == nullptr)
        return;

    for (auto& p : pending())
        if (effectId (*p.plugin) == effect)
            for (auto& prop : obj->getProperties())
            {
                const auto key = prop.name.toString();
                const auto v = (float) (double) prop.value;
                auto old = std::find_if (p.values.begin(), p.values.end(), [&] (auto& o) { return o.first == key; });
                if (old != p.values.end())
                    old->second = v;
                else
                    p.values.emplace_back (key, v);
            }
}

// Whether an existing plugin is the effect w describes.
inline bool sameKind (te::Plugin& p, const Wanted& w)
{
    if (w.plugin != nullptr)
        return p.getPluginType() == juce::String (te::ExternalPlugin::xmlTypeName)
            && p.state[te::IDs::filename].toString() == w.plugin->fileOrIdentifier;
    return p.getPluginType() == juce::String (w.type->xmlType);
}

// The hosted plugins' state, flushed now: {"<effect id>": "<base64>"}.
inline juce::var pluginStates (te::Edit& edit)
{
    auto obj = new juce::DynamicObject();

    for (auto* t : te::getAudioTracks (edit))
        for (auto* p : t->pluginList)
            if (auto* ext = dynamic_cast<te::ExternalPlugin*> (p); ext != nullptr && effectId (*p) != 0
                                                                   && ext->getAudioPluginInstance() != nullptr)
            {
                ext->flushPluginStateToValueTree();
                obj->setProperty (juce::String (effectId (*p)), p->state[te::IDs::state].toString());
            }

    return juce::var (obj);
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

        if (it == wanted.end() || ! sameKind (*p, *it))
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

        if (plugin == nullptr && w.plugin != nullptr)
        {
            auto v = te::ExternalPlugin::create (t.edit.engine, *w.plugin);
            v.setProperty (idProp(), (juce::int64) w.id, nullptr);

            if (w.state.isNotEmpty())
                v.setProperty (te::IDs::state, w.state, nullptr);  // restored when it loads

            plugin = t.edit.getPluginCache().createNewPlugin (v);

            if (plugin == nullptr)
                throw std::runtime_error (("effects: could not create " + w.plugin->name).toStdString());

            if (auto* ext = dynamic_cast<te::ExternalPlugin*> (plugin.get());
                ext != nullptr && ext->getAudioPluginInstance() == nullptr && ! ext->isInitialisingAsync())
                throw std::runtime_error (("effects: " + w.plugin->name + ": " + ext->getLoadError()).toStdString());

            setPluginValues (*plugin, w);
            t.pluginList.insertPlugin (plugin, index, nullptr);
            reshaped = true;
        }
        else if (plugin == nullptr)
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
        else if (t.pluginList.indexOf (plugin.get()) != index)
        {
            // Positions among the plugins: the list's state has other children
            // too, so comparing state indices saw a move on every update (a
            // playback restart and a forced re-send of every plugin value each
            // time, which fought a knob being turned in a plugin's window).
            auto& st = t.pluginList.state;
            st.moveChild (st.indexOf (plugin->state), st.indexOf (t.pluginList[index]->state), nullptr);
            reshaped = true;
        }

        if (w.plugin != nullptr)
            setPluginValues (*plugin, w);
        else
            for (size_t k = 0; k < w.type->params.size(); ++k)
                setValue (*plugin, w.type->params[k], w.values[k]);

        lowLatency().bypassed[w.id] = w.bypass;

        if (plugin->isEnabled() != wantEnabled (w.id))
            plugin->setEnabled (wantEnabled (w.id));
    }

    if (reshaped)
    {
        t.edit.restartPlayback();
        rebuilt();
    }

    return reshaped;
}
} // namespace daw::fx
