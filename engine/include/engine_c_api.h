/*
 * engine_c_api.h — the only seam between the C++ engine and Go (principle pri-qja99gd).
 *
 * Rules:
 *  - Opaque handles, PODs and error codes only. No C++ types, no exceptions cross.
 *  - Nothing here ever calls back into Go. Go polls (principle pri-0f6tvp1).
 *
 * Threading:
 *  - engine_init / engine_run_loop must be called on the process main thread
 *    (macOS: JUCE's message thread is the Cocoa main run loop).
 *  - Command functions (load/play/stop/...) may be called from any thread; they
 *    are marshalled to the message thread and block until done.
 *  - engine_get_meters / engine_get_peaks may be called from any non-audio thread
 *    and never touch the message thread.
 */
#ifndef ENGINE_C_API_H
#define ENGINE_C_API_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define ENGINE_MAX_METER_CHANNELS 8
#define ENGINE_ERR_LEN 256

enum engine_status {
    ENGINE_OK = 0,
    ENGINE_ERR = -1,          /* see engine_last_error() */
    ENGINE_ERR_NO_EDIT = -2,
    ENGINE_ERR_BAD_ARG = -3,
    ENGINE_ERR_BUSY = -4      /* meters: state is being swapped, try next tick */
};

typedef struct engine engine_t;

typedef struct {
    int32_t clip_id;
    double  length_sec;
    double  sample_rate;
    int32_t num_channels;
    int64_t num_frames;
} engine_clip_info_t;

typedef struct {
    double  position_sec;        /* audible timeline position */
    int32_t playing;
    int32_t num_channels;        /* valid entries in peak_db */
    float   peak_db[ENGINE_MAX_METER_CHANNELS];  /* master peak since last poll */
    int32_t xruns;               /* device overload count since device opened */
    float   cpu;                 /* 0..1 audio thread load */
    double  device_sample_rate;
    int32_t device_buffer_size;
    int32_t output_latency_samples;
    int32_t input_latency_samples;
} engine_meters_t;

/* Lifecycle (main thread). */
engine_t*   engine_create(void);
void        engine_destroy(engine_t*);
void        engine_run_loop(void);          /* blocks until engine_quit_loop() */
void        engine_quit_loop(void);         /* any thread */
const char* engine_last_error(engine_t*);   /* valid until next call on this handle */

/* Commands (any thread, marshalled to the message thread). */
int engine_load_file(engine_t*, const char* path, engine_clip_info_t* out);
int engine_play(engine_t*);
int engine_stop(engine_t*);
int engine_set_position(engine_t*, double seconds);
int engine_set_looping(engine_t*, int32_t looping);
int engine_set_master_gain_db(engine_t*, float db);
int engine_device_name(engine_t*, char* out, int32_t out_len);
/* 0 keeps the current value. The device reports what it actually granted via meters. */
int engine_configure_device(engine_t*, int32_t buffer_size, double sample_rate);

/* Polling (any non-audio thread; never blocks on the message thread). */
int engine_get_meters(engine_t*, engine_meters_t* out);

/* Waveform: min/max pairs per bin, interleaved per channel:
 * out[(bin * num_channels + ch) * 2 + {0:min,1:max}].
 * Returns number of bins written (>=0) or an error. */
int engine_get_peaks(engine_t*, int32_t clip_id, int32_t samples_per_bin,
                     float* out, int32_t max_bins, int32_t* out_num_channels);

#ifdef __cplusplus
}
#endif
#endif
