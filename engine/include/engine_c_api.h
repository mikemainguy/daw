/*
 * engine_c_api.h — the only seam between the C++ engine and Go (principle pri-qja99gd).
 *
 * Rules:
 *  - Opaque handles, PODs and error codes only. No C++ types, no exceptions cross.
 *  - Nothing here ever calls back into Go. Go polls (principle pri-0f6tvp1).
 *  - Go owns the project model and chooses every track/clip ID; the engine's Edit
 *    is a projection of that model (decision on que-4tx1vpn). IDs are opaque int64s.
 *
 * Threading:
 *  - engine_create / engine_run_loop must be called on the process main thread
 *    (macOS: JUCE's message thread is the Cocoa main run loop).
 *  - Command functions may be called from any thread; they are marshalled to the
 *    message thread and block until done.
 *  - engine_get_meters / engine_get_peaks / engine_audio_file_info may be called from
 *    any non-audio thread and never touch the message thread.
 */
#ifndef ENGINE_C_API_H
#define ENGINE_C_API_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define ENGINE_MAX_METER_CHANNELS 8
#define ENGINE_MAX_TRACK_METERS 256        /* tracks beyond this play unmetered */
#define ENGINE_MAX_TRACK_METER_CHANNELS 2
#define ENGINE_ERR_LEN 256

enum engine_status {
    ENGINE_OK = 0,
    ENGINE_ERR = -1,          /* see engine_last_error() */
    ENGINE_ERR_NO_EDIT = -2,
    ENGINE_ERR_BAD_ARG = -3,  /* includes unknown track/clip IDs */
    ENGINE_ERR_BUSY = -4      /* meters: state is being swapped, try next tick */
};

typedef struct engine engine_t;

typedef struct {
    double  length_sec;
    double  sample_rate;
    int32_t num_channels;
    int64_t num_frames;
} engine_audio_info_t;

/* Mixer state of one audio track.

   effects_json is the track's effects chain, in order, before its volume/pan:
     [{"id":5,"type":"reverb","bypass":false,"params":{"room":40,"wet":30}}, ..]
   NULL or "" means none. Types and parameters are those engine_effect_types lists;
   a missing parameter takes its default and values are clamped to range. Effects
   keep their state by id, so changing values or bypass never interrupts audio;
   adding, removing, reordering or changing an effect's type rebuilds the track's
   graph (the host refuses that during a record pass). Live input reaches the
   effects when monitored; recordings are taken before them (dry). */
typedef struct {
    int64_t id;
    float   gain_db;
    float   pan;          /* -1 (left) .. +1 (right) */
    int32_t mute;
    int32_t solo;
    const char* effects_json;
} engine_track_desc_t;

/* engine_effect_types writes the effects a track can use:
     [{"type":"reverb","name":"Reverb","params":[{"id":"room","name":"Room size",
       "min":0,"max":100,"default":30,"unit":"%"}, ..]}, ..]  */
int engine_effect_types(engine_t*, char* out, int32_t out_len);

/* Hosted AU effects (iss-hm0wkg6). Running a plugin's code can hang or crash, so
   the host scans each one in a child process and tells the engine what it found.

   engine_list_plugins writes the installed AU effects' identifiers (no plugin
   code runs): ["AudioUnit:Effects/aufx,rvb2,appl", ..].

   engine_scan_plugin is the child process's whole job: it initialises JUCE on the
   calling (main) thread, instantiates one plugin and writes
     {"identifier":..,"file":"AudioUnit:Effects/..","name":..,"manufacturer":..,"format":..,"version":..,
      "category":..,"inputs":2,"outputs":2,"desc":"<PLUGIN .../>",
      "params":[{"id":"0","name":"Dry/Wet","default":0.5,"steps":0,"label":"%",
                 "texts":["0 %", .., "100 %"]}, ..]}
   texts are the plugin's own display of the parameter across its range: every
   step of a discrete parameter, else 101 evenly spaced values.
   or, on ENGINE_ERR, the reason as plain text. Needs no engine_t.

   engine_set_plugins adds scanned plugins: a JSON array of their "desc" strings.
   A track effect of type "plugin:<identifier>" then loads that plugin; its
   params are {"<param id>": 0..1}, and "state" (base64) is restored first.

   engine_effect_states writes the plugins' current state for saving:
     {"<effect id>": "<base64>", ..}  */
int engine_list_plugins(engine_t*, char* out, int32_t out_len);
int engine_scan_plugin(const char* format, const char* identifier, char* out, int32_t out_len);
int engine_set_plugins(engine_t*, const char* json);
/* For tests only: what turning a knob in the plugin's own window does (the
 * plugin sets the parameter and tells the host). value is 0..1. */
int engine_test_window_turn(engine_t*, int64_t effect_id, const char* param, float value);

/* Low-latency monitoring: while any track plays its live input, effects that
 * add more than limit_ms are switched off (and every bypassed effect leaves the
 * graph), so nothing delays the live input. On by default, 10 ms. */
int engine_set_low_latency(engine_t*, int32_t on, float limit_ms);

/* JSON {"latency": {"<effect id>": seconds}, "skipped": [ids], "active": bool}:
 * what each effect delays its track by, and what low-latency monitoring has
 * switched off. */
int engine_effect_latency(engine_t*, char* out, int32_t out_len);

int engine_effect_states(engine_t*, char* out, int32_t out_len);

/* The plugin's own window (iss-62bmy23), on this Mac's screen.
   engine_effect_open_window opens (or raises) a plugin effect's editor window;
   a plugin with no editor gets a generic one. The window closes itself when its
   effect or track is removed, and all close when the edit is rebuilt.
   engine_effect_window_values writes the parameter values of every effect whose
   window is open, for the host to follow changes made there:
     {"<effect id>": {"<param id>": 0..1, ..}, ..}  */
int engine_effect_open_window(engine_t*, int64_t effect_id);
int engine_effect_window_values(engine_t*, char* out, int32_t out_len);

/* An audio clip: [offset_sec, offset_sec + length_sec) of the source file, placed at start_sec.
   Where clips on a track overlap, only the one with the highest (layer, id) is heard;
   the others play where nothing above covers them. */
typedef struct {
    int64_t     id;
    int64_t     track_id;
    const char* path;     /* absolute path; ignored by engine_clip_set */
    double      start_sec;
    double      offset_sec;
    double      length_sec;
    float       gain_db;
    int64_t     layer;    /* >= 0 */
} engine_clip_desc_t;

/* A whole project, for engine_build_edit. Tracks are in display order. */
typedef struct {
    double  tempo_bpm;
    int32_t time_sig_num;
    int32_t time_sig_den;
    float   master_gain_db;
    const engine_track_desc_t* tracks;
    int32_t num_tracks;
    const engine_clip_desc_t* clips;
    int32_t num_clips;
} engine_edit_desc_t;

typedef struct {
    double  position_sec;        /* audible timeline position */
    int32_t playing;
    int32_t num_channels;        /* valid entries in peak_db */
    float   peak_db[ENGINE_MAX_METER_CHANNELS];  /* master peak (post-fader) since last poll */
    int32_t xruns;               /* device overload count since device opened */
    float   cpu;                 /* 0..1 audio thread load */
    double  device_sample_rate;
    int32_t device_buffer_size;
    int32_t output_latency_samples;
    int32_t input_latency_samples;
} engine_meters_t;

/* Post-fader peak of one track since the last poll. */
typedef struct {
    int64_t track_id;
    int32_t num_channels;
    float   peak_db[ENGINE_MAX_TRACK_METER_CHANNELS];
} engine_track_meter_t;

/* Lifecycle (main thread). */
engine_t*   engine_create(void);
void        engine_destroy(engine_t*);
void        engine_run_loop(void);          /* blocks until engine_quit_loop() */
void        engine_quit_loop(void);         /* any thread */
const char* engine_last_error(engine_t*);   /* valid until next call on this handle */

/* Device (any thread, marshalled). 0 keeps the current value; the device reports
 * what it actually granted via meters. */
int engine_configure_device(engine_t*, int32_t buffer_size, double sample_rate);
int engine_device_name(engine_t*, char* out, int32_t out_len);

/* Device selection. JSON out-parameters are NUL-terminated UTF-8; when out_len is
   too small they fail with ENGINE_ERR_BAD_ARG.

   engine_list_devices rescans and writes
     [{"type":"CoreAudio","inputs":[..],"outputs":[..],"defaultInput":"..","defaultOutput":".."}, ..]
   engine_current_device writes
     {"type","input","extraInputs":[..],"output","sampleRate","bufferSize","inputChannels",
      "outputChannels","sampleRates":[..],"bufferSizes":[..]}   ("" names when nothing is open)
   engine_open_device opens a device; a NULL or empty type keeps the current type,
   a NULL or empty input/output name means that type's system default, and
   input "none" opens no input. 0 sample_rate / buffer_size let the device choose.

   Several input devices (CoreAudio only): extra_inputs names more input devices to
   record from alongside `input`. The engine builds a private aggregate of them
   (iss-qtpdqnd); JUCE clocks it to the output with drift correction. Tracks still
   name the real device and channel; the engine maps them into the aggregate. The
   aggregate never appears in any list or in engine_current_device. */
typedef struct {
    const char* type;
    const char* input;
    const char* output;
    double      sample_rate;
    int32_t     buffer_size;
    const char* const* extra_inputs;   /* may be NULL when num_extra_inputs is 0 */
    int32_t     num_extra_inputs;
} engine_device_setup_t;

int engine_list_devices(engine_t*, char* out, int32_t out_len);
int engine_current_device(engine_t*, char* out, int32_t out_len);
int engine_open_device(engine_t*, const engine_device_setup_t* setup);

/* Edit structure (any thread, marshalled). engine_build_edit replaces the current
 * Edit with one built from the description, in a single message-thread call. */
int engine_build_edit(engine_t*, const engine_edit_desc_t*);
int engine_set_tempo(engine_t*, double bpm, int32_t time_sig_num, int32_t time_sig_den);
int engine_set_master_gain_db(engine_t*, float db);

/* The metronome (iss-0d1wgr6): Tracktion's click on the main output, after the
 * master meter and never in takes. level is 0.2..1 (Tracktion's range);
 * record_only plays it only while recording; count_in_bars (0..2) is played
 * before a recording starts, whether or not the click is on. Kept across
 * engine_build_edit. */
int engine_set_metronome(engine_t*, int32_t on, float level, int32_t record_only, int32_t count_in_bars);

/* index: position among audio tracks; < 0 or past the end appends. */
int engine_track_add(engine_t*, const engine_track_desc_t*, int32_t index);
int engine_track_remove(engine_t*, int64_t track_id);
int engine_track_move(engine_t*, int64_t track_id, int32_t index);
int engine_track_set(engine_t*, const engine_track_desc_t*);   /* gain/pan/mute/solo/effects */

int engine_clip_add(engine_t*, const engine_clip_desc_t*);
int engine_clip_set(engine_t*, const engine_clip_desc_t*);     /* move (incl. to another track), trim, gain */
int engine_clip_remove(engine_t*, int64_t clip_id);

/* Track inputs (any thread, marshalled).

   A track records from one input: a mono channel or stereo pair of the open audio
   input device, or a MIDI input device, both named as the devices list them. The
   engine keeps each track's wanted input and applies it in the background, because
   Tracktion builds input devices asynchronously: a call succeeds once the wish is
   stored, and engine_input_status says whether it took effect. An input that is not
   connected stays wanted and is applied when it appears. Wishes are dropped with
   their track and by engine_build_edit (a new Edit may reuse IDs): set them again after it.

   engine_list_inputs writes every connected input device, open or not:
     {"audio":[{"device":"..","channels":["..",..],"open":true}, ..],"midi":["..",..]}
   ("open": the device is open now, so its tracks can be ready)
   engine_input_status writes one entry per track with a wanted input:
     [{"trackId":1,"state":"ready"|"pending"|"unavailable","armed":true,"monitoring":false}, ..]
   "pending" means the device exists and is being set up; "unavailable" that it is not connected. */
enum engine_input_kind {
    ENGINE_INPUT_NONE  = 0,
    ENGINE_INPUT_AUDIO = 1,
    ENGINE_INPUT_MIDI  = 2
};

enum engine_monitor_mode {
    ENGINE_MONITOR_AUTO = 0,   /* monitor while armed */
    ENGINE_MONITOR_OFF  = 1,
    ENGINE_MONITOR_ON   = 2
};

typedef struct {
    int32_t     kind;            /* engine_input_kind */
    const char* device;          /* audio input device name, or MIDI input name */
    int32_t     first_channel;   /* audio: 0-based channel in the device */
    int32_t     num_channels;    /* audio: 1 or 2 */
    int32_t     monitor;         /* engine_monitor_mode */
} engine_input_desc_t;

int engine_track_set_input(engine_t*, int64_t track_id, const engine_input_desc_t*);
int engine_track_set_armed(engine_t*, int64_t track_id, int32_t armed);
int engine_list_inputs(engine_t*, char* out, int32_t out_len);
int engine_input_status(engine_t*, char* out, int32_t out_len);

/* Recording (any thread, marshalled).

   engine_set_record_folder names the existing directory new takes are written to
   (the project bundle's audio/); NULL or "" clears it.
   engine_record starts a record pass at the current position on every armed track
   whose input is ready: 24-bit WAV at the device rate, written by Tracktion's
   recording thread (nothing on the audio thread). Looping is switched off for the
   pass; Go restores it. Fails with BAD_ARG when no folder is set or no armed input
   is ready. Only audio inputs record for now; armed MIDI inputs monitor only.
   engine_stop ends the pass, keeping what was recorded.
   engine_record_poll writes
     {"recording":true|false,"interrupted":true|false,
      "takes":[{"trackId":1,"path":"/abs.wav","startSec":..,"offsetSec":..,"lengthSec":..}, ..]}
   and hands each finished take over exactly once. "interrupted" (reported once)
   means the last pass ended without engine_stop, e.g. because the audio device
   went away; its takes may be lost. During a pass the engine changes no devices
   and pauses Tracktion's MIDI hot-plug scan. The engine does not keep the
   take as a clip: Go adds it to the model, and so to the Edit, like any clip.
   "recording" stays true until every take of the pass has been reported. */
int engine_set_record_folder(engine_t*, const char* dir);
int engine_record(engine_t*, double* start_sec);   /* start_sec (may be NULL): where takes begin */
int engine_record_poll(engine_t*, char* out, int32_t out_len);

/* Transport (any thread, marshalled). */
int engine_play(engine_t*);
int engine_stop(engine_t*);
int engine_set_position(engine_t*, double seconds);
int engine_set_looping(engine_t*, int32_t looping);
int engine_set_loop_range(engine_t*, double start_sec, double end_sec);

/* Polling (any non-audio thread; never blocks on the message thread).
 * Master and track peaks come from lock-free taps: the audio thread only does
 * atomic max-updates, this call atomically takes-and-clears (pri-0f6tvp1).
 * Fills up to max_tracks track meters (unordered; match by track_id). */
int engine_get_meters(engine_t*, engine_meters_t* out,
                      engine_track_meter_t* tracks, int32_t max_tracks, int32_t* num_tracks);

/* Input meters (iss-3n5n0cg): for each track with an available audio input, the
 * peak of its input channels (up to 2) since the last call, straight from the
 * device: before effects, fader, arming or monitoring. Lock-free, any thread. */
int engine_get_input_meters(engine_t*, engine_track_meter_t* out, int32_t max, int32_t* num);

/* The device's own input gain for a track's input channels, 0..1 (dec-n5ev2dd):
 * per channel where the device has it, else the device's master input gain.
 * ENGINE_ERR_BAD_ARG when the track has no audio input or the device has no
 * gain to set. The current value is engine_input_status's "gain" (absent when
 * the device has none). Shared by every track on those channels. */
int engine_set_track_input_gain(engine_t*, int64_t track_id, float gain);

/* Audio files (any non-audio thread). */
int engine_audio_file_info(engine_t*, const char* path, engine_audio_info_t* out);

/* Waveform of a source file: min/max pairs per bin, interleaved per channel:
 * out[(bin * num_channels + ch) * 2 + {0:min,1:max}], at most 2 channels.
 * Returns number of bins written (>=0) or an error. */
int engine_get_peaks(engine_t*, const char* path, int32_t samples_per_bin,
                     float* out, int32_t max_bins, int32_t* out_num_channels);

/* The same from start_frame on: the detail of a stretch of a long file when the
 * timeline is zoomed in (iss-qy8c43m), without reading the rest. */
int engine_get_peaks_from(engine_t*, const char* path, int64_t start_frame, int32_t samples_per_bin,
                          float* out, int32_t max_bins, int32_t* out_num_channels);

/* Tempo detection (iss-4xcbrp1; any non-audio thread, may take a second or two):
 * one steady tempo for [offset_sec, offset_sec+length_sec) of a file, at
 * beats_per_bar beats a bar. Times are seconds in the file. hint_bpm > 0 looks
 * only within 4% of it (to get the beats and downbeat for a reading the user
 * chose, such as double time); 0 searches 60..200 BPM. */
typedef struct {
    double bpm;
    double first_beat_sec;  /* the first beat at or after offset_sec */
    double downbeat_sec;    /* the first beat that starts a bar */
    double confidence;      /* beat strength over the average; under ~1.5 is a guess */
    double alternatives[2]; /* other plausible tempos (not double or half), 0 if none */
} engine_tempo_t;

int engine_detect_tempo(engine_t*, const char* path, double offset_sec, double length_sec,
                        int32_t beats_per_bar, double hint_bpm, engine_tempo_t* out);

#ifdef __cplusplus
}
#endif
#endif
