// Tempo and downbeat detection (iss-4xcbrp1, dec-rptsd8g): one steady tempo for
// a stretch of audio, where its beats fall, and which beat starts a bar. Pure
// computation on any non-audio thread; never touches the message thread.
//
// 1. Onset envelope: spectral flux of log magnitudes (1024-point FFT, ~11.6 ms
//    hop, frames centred on their time), the local mean subtracted, half-wave
//    rectified. A second envelope of linear magnitudes under 200 Hz (kick
//    drum, bass) marks downbeats.
// 2. Tempo: autocorrelation of the envelope over 60..200 BPM, each lag also
//    credited with its double, weighted by a prior around 120 BPM. The next-best
//    distinct readings are offered too. Measured on 40 Apple Loops (hip-hop
//    heavy, many swung): 12 right, 19 double or half, 9 off (mostly 4:3, from
//    triplet hi-hats); the truth was among the readings (×2, ÷2 included) for
//    38. Splitting the envelope into bands did better on swung loops but read
//    plain rock (kick 1 and 3, snare 2 and 4) at half time, so it was dropped.
// 3. Refine: the beat period and phase that best line up with the envelope
//    over the whole stretch (fractional frames), so a long clip pins the tempo
//    to a few hundredths of a BPM.
// 4. Downbeat: of the beats-per-bar positions, the one with the most low-band
//    onset energy (linear magnitudes, so a kick outweighs a snare's noise);
//    the first beat with sound on it wins unless it has under 40% of the
//    strongest's (players and loops usually start on 1). With the right tempo,
//    on a bar line for 25 of the 40 loops; the user can move bar 1 by a beat.
//    Octave errors (double or half time) and a downbeat a beat or two off are
//    left to the user to correct.
#pragma once

#include <juce_audio_formats/juce_audio_formats.h>
#include <juce_dsp/juce_dsp.h>
#include <algorithm>
#include <cmath>
#include <optional>
#include <string>
#include <vector>

namespace daw::tempo
{
struct Result
{
    double bpm = 0;
    std::vector<double> alternatives;   // other plausible tempos (not ×2 or ÷2), best first
    double firstBeat = 0;    // seconds in the file: the first beat at or after the stretch's start
    double downbeat = 0;     // seconds in the file: the first beat that starts a bar
    double confidence = 0;   // how much stronger the beats are than the envelope on average (1 = none)
};

static constexpr int fftOrder = 10, fftSize = 1 << fftOrder;
static constexpr double maxSeconds = 600;   // longer stretches: the first 10 minutes

// Linear interpolation into v at fractional index x (0 outside).
inline float at (const std::vector<float>& v, double x)
{
    if (x < 0)
        return 0;
    const auto i = (size_t) x;
    if (i + 1 >= v.size())
        return i < v.size() ? v[i] : 0.0f;
    const auto f = (float) (x - (double) i);
    return v[i] * (1 - f) + v[i + 1] * f;
}

// Subtract a centred moving average (about 0.4 s) and keep what is above it.
inline void rectifyAboveMean (std::vector<float>& o, int window)
{
    std::vector<double> sum (o.size() + 1, 0.0);
    for (size_t i = 0; i < o.size(); ++i)
        sum[i + 1] = sum[i] + o[i];

    std::vector<float> out (o.size());
    for (size_t i = 0; i < o.size(); ++i)
    {
        const auto a = (size_t) std::max (0, (int) i - window / 2);
        const auto b = std::min (o.size(), i + (size_t) window / 2 + 1);
        out[i] = std::max (0.0f, o[i] - (float) ((sum[b] - sum[a]) / (double) (b - a)));
    }
    o = std::move (out);
}

// hintBpm > 0 searches only within 4% of it (the user chose that reading).
inline std::optional<Result> detect (juce::AudioFormatReader& r, double offset, double length,
                                     int beatsPerBar, double hintBpm, std::string& error)
{
    const double sr = r.sampleRate;
    if (sr <= 0 || r.numChannels == 0)
    {
        error = "unreadable audio";
        return {};
    }

    const auto start = (juce::int64) std::max (0.0, offset * sr);
    const auto end = std::min (r.lengthInSamples, start + (juce::int64) (std::min (length, maxSeconds) * sr));

    if (end - start < (juce::int64) (4 * sr))
    {
        error = "need at least 4 seconds of audio to find a tempo";
        return {};
    }

    // Mono.
    const int n = (int) (end - start);
    juce::AudioBuffer<float> buf ((int) r.numChannels, n);
    r.read (&buf, 0, n, start, true, true);
    std::vector<float> mono ((size_t) n, 0.0f);
    for (int ch = 0; ch < buf.getNumChannels(); ++ch)
        juce::FloatVectorOperations::add (mono.data(), buf.getReadPointer (ch), n);

    // 1. Onset envelopes.
    const int hop = juce::jmax (1, juce::roundToInt (sr / 86.1328125));   // 512 at 44.1 kHz
    const double frameRate = sr / hop;
    const int lowBins = juce::jmax (2, (int) (200.0 * fftSize / sr));
    juce::dsp::FFT fft (fftOrder);
    std::vector<float> window ((size_t) fftSize), work ((size_t) fftSize * 2);
    juce::dsp::WindowingFunction<float>::fillWindowingTables (window.data(), (size_t) fftSize,
                                                              juce::dsp::WindowingFunction<float>::hann, false);
    std::vector<float> prev ((size_t) fftSize / 2 + 1, 0.0f), cur (prev.size());
    std::vector<float> prevLin (prev.size(), 0.0f), curLin (prev.size());
    std::vector<float> flux, low;

    // Frame i is centred on sample i * hop (silence before the start), so an
    // attack right at the start is seen and frames map straight to time.
    for (int pos = -fftSize / 2; pos + fftSize / 2 <= n; pos += hop)
    {
        for (int i = 0; i < fftSize; ++i)
            work[(size_t) i] = pos + i >= 0 && pos + i < n ? mono[(size_t) (pos + i)] * window[(size_t) i] : 0.0f;
        std::fill (work.begin() + fftSize, work.end(), 0.0f);
        fft.performFrequencyOnlyForwardTransform (work.data(), true);

        float f = 0, fl = 0;
        for (size_t b = 1; b < cur.size(); ++b)
        {
            cur[b] = std::log1p (100.0f * work[b]);
            const auto d = std::max (0.0f, cur[b] - prev[b]);
            f += d;
            if ((int) b < lowBins)
            {
                curLin[b] = work[b];
                fl += std::max (0.0f, curLin[b] - prevLin[b]);
            }
        }
        flux.push_back (f);
        low.push_back (fl);
        std::swap (prev, cur);
        std::swap (prevLin, curLin);
    }

    const int meanWindow = juce::jmax (3, (int) (0.4 * frameRate));
    rectifyAboveMean (flux, meanWindow);
    rectifyAboveMean (low, meanWindow);

    double mean = 0;
    for (auto v : flux)
        mean += v;
    mean /= (double) flux.size();
    if (mean <= 0)
    {
        error = "no rhythm found (the audio is silent or steady)";
        return {};
    }

    // 2. Coarse tempo: autocorrelation over 60..200 BPM (or near the hint), each
    //    lag also credited with its double, times a prior around 120 BPM.
    const auto nf = (int) flux.size();
    auto ac = [&] (int lag)
    {
        if (lag <= 0 || lag >= nf - 1)
            return 0.0;
        double s = 0;
        for (int i = lag; i < nf; ++i)
            s += (double) flux[(size_t) i] * flux[(size_t) (i - lag)];
        return s / (double) (nf - lag);
    };
    const bool hinted = hintBpm > 0;
    const double loBpm = hinted ? hintBpm * 0.96 : 60.0, hiBpm = hinted ? hintBpm * 1.04 : 200.0;
    const int lagMin = juce::jmax (2, (int) std::floor (frameRate * 60.0 / hiBpm));
    const int lagMax = (int) std::ceil (frameRate * 60.0 / loBpm);
    if (2 * lagMax >= nf)
    {
        error = "need a longer stretch of audio to find a tempo";
        return {};
    }

    std::vector<double> scores ((size_t) lagMax + 1, 0.0);
    int bestLag = lagMin;
    for (int lag = lagMin; lag <= lagMax; ++lag)
    {
        const double oct = std::log2 (frameRate * 60.0 / lag / 120.0);
        const double prior = hinted ? 1.0 : std::exp (-0.5 * oct * oct);
        scores[(size_t) lag] = (ac (lag) + 0.5 * ac (2 * lag)) * prior;
        if (scores[(size_t) lag] > scores[(size_t) bestLag])
            bestLag = lag;
    }

    // Other readings worth offering: the next strongest peaks that are not
    // double, half or the same as one already chosen (triplet and swing feels
    // often read 4:3 or 3:2 off).
    std::vector<double> chosen { frameRate * 60.0 / bestLag };
    if (! hinted)
    {
        std::vector<int> peaks;
        for (int lag = lagMin + 1; lag < lagMax; ++lag)
            if (scores[(size_t) lag] > scores[(size_t) lag - 1] && scores[(size_t) lag] >= scores[(size_t) lag + 1])
                peaks.push_back (lag);
        std::sort (peaks.begin(), peaks.end(), [&] (int a, int b) { return scores[(size_t) a] > scores[(size_t) b]; });
        for (int lag : peaks)
        {
            const double bpm = frameRate * 60.0 / lag;
            bool distinct = scores[(size_t) lag] > 0.3 * scores[(size_t) bestLag];
            for (double c : chosen)
                for (double f : { 0.5, 1.0, 2.0 })
                    distinct = distinct && std::abs (bpm / (c * f) - 1.0) > 0.04;
            if (distinct && chosen.size() < 3)
                chosen.push_back (bpm);
        }
    }

    // 3. Refine period and phase together over the whole stretch.
    auto comb = [&] (double period, double phase)
    {
        double s = 0;
        int k = 0;
        for (double x = phase; x < nf; x += period, ++k)
            s += at (flux, x);
        return k > 0 ? s / k : 0.0;
    };
    double period = bestLag, phase = 0, best = -1;
    for (double p = bestLag * 0.97; p <= bestLag * 1.03; p += 0.005)
        for (double ph = 0; ph < p; ph += 0.5)
            if (const double s = comb (p, ph); s > best)
                best = s, period = p, phase = ph;
    // and the phase once more at a finer step
    for (double ph = std::max (0.0, phase - 0.5); ph <= phase + 0.5; ph += 0.05)
        if (const double s = comb (period, ph); s > best)
            best = s, phase = ph;

    // 4. Downbeat: the bar position with the most low-band onset energy.
    const int bpb = juce::jlimit (1, 32, beatsPerBar);
    std::vector<double> bar ((size_t) bpb, 0.0);
    double beatMean = 0;
    int k = 0;
    for (double x = phase; x < nf; x += period, ++k)
    {
        bar[(size_t) (k % bpb)] += at (low, x);
        beatMean += at (flux, x);
    }
    beatMean /= std::max (1, k);
    int down = 0;
    for (int j = 1; j < bpb; ++j)
        if (bar[(size_t) j] > bar[(size_t) down])
            down = j;
    // Where the music starts: the first beat with a real onset on it.
    int startBeat = 0;
    for (double x = phase; x < nf && at (flux, x) < 0.3 * beatMean; x += period)
        ++startBeat;
    if (const int j = startBeat % bpb; bar[(size_t) j] >= 0.4 * bar[(size_t) down])
        down = j;

    const auto secondsAt = [&] (double frame) { return (double) (start + frame * hop) / sr; };
    Result res;
    res.bpm = frameRate * 60.0 / period;
    res.firstBeat = secondsAt (phase);
    res.downbeat = secondsAt (phase + down * period);
    res.confidence = best / mean;
    res.alternatives.assign (chosen.begin() + 1, chosen.end());
    return res;
}
} // namespace daw::tempo
