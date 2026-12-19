// AU effect plugins (iss-hm0wkg6). Included by engine_c_api.cpp only.
//
// Instantiating a plugin runs its code, and a bad one can hang or crash: the
// host scans each plugin in a child process (`daw -scan-plugin`, which calls
// scanOne) and keeps the results. This process only lists identifiers, which
// asks CoreAudio's registry and runs no plugin code, and loads plugins the host
// has already scanned (engine_set_plugins). Message thread only.
#pragma once

#include <juce_audio_processors/juce_audio_processors.h>
#include <tracktion_engine/tracktion_engine.h>

#include <atomic>
#include <map>
#include <memory>
#include <string>

namespace daw::plugins
{
// The plugin's own stable id for a parameter: the AU parameter id, or the index.
inline juce::String paramKey (juce::AudioProcessorParameter& p, int index)
{
    if (auto hosted = dynamic_cast<juce::HostedAudioProcessorParameter*> (&p))
        if (auto id = hosted->getParameterID(); id.isNotEmpty())
            return id;
    return juce::String (index);
}

inline juce::AudioProcessorParameter* findParam (juce::AudioPluginInstance& pi, const juce::String& key)
{
    auto& params = pi.getParameters();
    for (int i = 0; i < params.size(); ++i)
        if (paramKey (*params[i], i) == key)
            return params[i];
    return nullptr;
}

// Effect identifiers of the installed AUs (no plugin code runs).
inline juce::StringArray listEffects()
{
    juce::AudioUnitPluginFormat au;
    juce::StringArray out;
    for (auto& id : au.searchPathsForPlugins ({}, true, true))
        if (id.startsWith ("AudioUnit:Effects/"))
            out.add (id);
    return out;
}

// How the plugin itself writes a parameter's values, sampled across its range
// (every step of a discrete one with up to 101 steps, else 101 points): the UI
// shows the nearest, so knobs read "250 ms" without asking the engine.
inline juce::var texts (juce::AudioProcessorParameter& p)
{
    const int steps = p.getNumSteps();
    const bool discrete = (p.isDiscrete() || p.isBoolean()) && steps > 1 && steps <= 101;
    const int n = discrete ? steps : 101;
    const auto label = p.getLabel().trim();
    juce::Array<juce::var> out;

    for (int i = 0; i < n; ++i)
    {
        auto t = p.getText ((float) i / (float) (n - 1), 24).trim();

        if (label.isNotEmpty() && t.isNotEmpty() && ! t.endsWithIgnoreCase (label))
            t << " " << label;

        out.add (t);
    }

    return out;
}

// What a scan reports: the description (as JUCE XML, for engine_set_plugins)
// plus what the host shows: name, maker, the parameters.
inline juce::var describe (juce::AudioPluginInstance& pi)
{
    auto desc = pi.getPluginDescription();
    auto obj = new juce::DynamicObject();
    obj->setProperty ("identifier", desc.createIdentifierString());
    obj->setProperty ("file", desc.fileOrIdentifier);
    obj->setProperty ("name", desc.name);
    obj->setProperty ("manufacturer", desc.manufacturerName);
    obj->setProperty ("format", desc.pluginFormatName);
    obj->setProperty ("version", desc.version);
    obj->setProperty ("category", desc.category);
    obj->setProperty ("inputs", desc.numInputChannels);
    obj->setProperty ("outputs", desc.numOutputChannels);
    obj->setProperty ("desc", desc.createXml()->toString (juce::XmlElement::TextFormat().singleLine().withoutHeader()));

    juce::Array<juce::var> params;
    auto& ps = pi.getParameters();

    for (int i = 0; i < ps.size(); ++i)
    {
        auto& p = *ps[i];
        if (! p.isAutomatable())
            continue;
        auto po = new juce::DynamicObject();
        po->setProperty ("id", paramKey (p, i));
        po->setProperty ("name", p.getName (64));
        po->setProperty ("default", p.getDefaultValue());
        po->setProperty ("steps", p.isDiscrete() || p.isBoolean() ? p.getNumSteps() : 0);
        po->setProperty ("label", p.getLabel());
        po->setProperty ("texts", texts (p));
        params.add (juce::var (po));
    }

    obj->setProperty ("params", params);
    return juce::var (obj);
}

// The scan child's work: instantiate one plugin, describe it. Runs the message
// loop until the plugin is created (AUv3 plugins need it running), so it must be
// called on the main thread of a process that runs nothing else.
inline juce::var scanOne (const juce::String& format, const juce::String& identifier, juce::String& error)
{
    juce::AudioPluginFormatManager fm;
    juce::addDefaultFormatsToManager (fm);
    juce::AudioPluginFormat* fmt = nullptr;

    for (auto* f : fm.getFormats())
        if (f->getName() == format)
            fmt = f;

    if (fmt == nullptr)
    {
        error = "unknown plugin format " + format;
        return {};
    }

    juce::PluginDescription d;
    d.pluginFormatName = format;
    d.fileOrIdentifier = identifier;
    juce::var result;
    std::atomic<bool> done { false };

    fmt->createPluginInstanceAsync (d, 44100.0, 512, [&] (std::unique_ptr<juce::AudioPluginInstance> pi, const juce::String& err)
    {
        if (pi == nullptr)
            error = err.isNotEmpty() ? err : juce::String ("could not create the plugin");
        else
            result = describe (*pi);
        done = true;
        juce::MessageManager::getInstance()->stopDispatchLoop();
    });

    if (! done)
        juce::MessageManager::getInstance()->runDispatchLoop();

    return result;
}
// ---- the plugin's own window (iss-62bmy23) -----------------------------------
//
// A window keeps its plugin alive (Plugin::Ptr), so removing the effect, its
// track or the whole edit can never leave the editor pointing at a deleted
// processor; the window notices it was removed and closes itself. Before the
// Edit itself goes, closeAll() must run. Message thread only.

namespace te = tracktion;

class EffectWindow : public juce::DocumentWindow, private juce::Timer
{
public:
    EffectWindow (int64_t effectIdIn, te::Plugin::Ptr p, juce::AudioPluginInstance& pi, const juce::String& title)
        : juce::DocumentWindow (title, juce::Colours::darkgrey, juce::DocumentWindow::closeButton | juce::DocumentWindow::minimiseButton),
          effectId (effectIdIn), plugin (std::move (p))
    {
        instance = &pi;
        std::unique_ptr<juce::AudioProcessorEditor> ed (pi.createEditorIfNeeded());

        if (ed == nullptr)
            ed = std::make_unique<juce::GenericAudioProcessorEditor> (pi);

        setUsingNativeTitleBar (true);
        setContentOwned (ed.release(), true);
        if (auto* e = dynamic_cast<juce::AudioProcessorEditor*> (getContentComponent()))
            setResizable (e->isResizable(), false);
        centreWithSize (getWidth(), getHeight());
        setVisible (true);
        juce::Process::makeForegroundProcess();
        toFront (true);
        startTimerHz (4);
    }

    ~EffectWindow() override
    {
        stopTimer();
        clearContentComponent();   // the editor goes before the plugin it edits
    }

    te::Plugin& getPlugin() { return *plugin; }

    // Gone: the effect was removed, or Tracktion replaced the instance this
    // window's editor belongs to.
    bool removed() const
    {
        auto* ext = dynamic_cast<te::ExternalPlugin*> (plugin.get());
        return ! plugin->state.isAChildOf (plugin->edit.state) || ext == nullptr || ext->getAudioPluginInstance() != instance;
    }

    std::function<void (int64_t)> onClose;

private:
    void closeButtonPressed() override { requestClose(); }

    void timerCallback() override
    {
        if (removed())
            requestClose();
    }

    void requestClose()
    {
        stopTimer();
        juce::MessageManager::callAsync ([cb = onClose, id = effectId] { if (cb) cb (id); });
    }

    int64_t effectId;
    te::Plugin::Ptr plugin;
    juce::AudioPluginInstance* instance = nullptr;
};

class Windows
{
public:
    // Opens (or brings to the front) the window of effect id, hosted by plugin.
    void open (int64_t id, te::Plugin& plugin)
    {
        if (auto it = windows.find (id); it != windows.end() && &it->second->getPlugin() == &plugin)
        {
            it->second->toFront (true);
            return;
        }

        close (id);
        auto* ext = dynamic_cast<te::ExternalPlugin*> (&plugin);
        auto* pi = ext != nullptr ? ext->getAudioPluginInstance() : nullptr;

        if (pi == nullptr)
            throw std::runtime_error ("this effect has no plugin window (not a plugin, or still loading)");

        auto w = std::make_unique<EffectWindow> (id, &plugin, *pi, ext->getName());
        w->onClose = [this] (int64_t closed) { close (closed); };
        windows[id] = std::move (w);
    }

    void close (int64_t id)    { windows.erase (id); }
    void closeAll()            { windows.clear(); }

    // The current parameter values of every effect with an open window:
    // {"<effect id>": {"<param id>": 0..1}}.
    juce::var values()
    {
        auto obj = new juce::DynamicObject();

        for (auto& [id, w] : windows)
        {
            auto* ext = dynamic_cast<te::ExternalPlugin*> (&w->getPlugin());
            auto* pi = ext != nullptr ? ext->getAudioPluginInstance() : nullptr;

            if (pi == nullptr || w->removed())   // closing (asynchronously)
                continue;

            auto po = new juce::DynamicObject();
            auto& ps = pi->getParameters();

            for (int i = 0; i < ps.size(); ++i)
                if (ps[i]->isAutomatable())
                    po->setProperty (paramKey (*ps[i], i), ps[i]->getValue());

            obj->setProperty (juce::String (id), juce::var (po));
        }

        return juce::var (obj);
    }

private:
    std::map<int64_t, std::unique_ptr<EffectWindow>> windows;
};

inline Windows& windows()
{
    static Windows w;
    return w;
}
} // namespace daw::plugins
