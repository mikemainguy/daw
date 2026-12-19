// AU effect plugins (iss-hm0wkg6). Included by engine_c_api.cpp only.
//
// Instantiating a plugin runs its code, and a bad one can hang or crash: the
// host scans each plugin in a child process (`daw -scan-plugin`, which calls
// scanOne) and keeps the results. This process only lists identifiers, which
// asks CoreAudio's registry and runs no plugin code, and loads plugins the host
// has already scanned (engine_set_plugins). Message thread only.
#pragma once

#include <juce_audio_processors/juce_audio_processors.h>

#include <atomic>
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
} // namespace daw::plugins
