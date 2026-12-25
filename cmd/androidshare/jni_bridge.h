#ifndef REMOTE_ASSIST_JNI_BRIDGE_H
#define REMOTE_ASSIST_JNI_BRIDGE_H

#include <stdint.h>

void jni_emit_event(const uint8_t* event_name, int event_name_len,
                    const uint8_t* data_json, int data_json_len);
void jni_desktop_stream_control(int active, int fps, int max_width, int quality,
                                const uint8_t* codec, int codec_len);
void jni_request_keyframe(void);
void jni_set_video_bitrate(int bitrate_bps);
int jni_screen_capture(int max_width, int quality, uint8_t** out_buf, int* out_len,
                       int* out_w, int* out_h, int* out_sw, int* out_sh,
                       uint8_t** out_err, int* out_err_len);
int jni_desktop_input(const uint8_t* events_json, int events_len, int screen_w, int screen_h,
                      uint8_t** out_err, int* out_err_len);

#endif
