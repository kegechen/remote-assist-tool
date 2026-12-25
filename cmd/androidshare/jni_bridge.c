//go:build android

#include <jni.h>
#include <stdlib.h>
#include <string.h>
#include "jni_bridge.h"

extern void goAndroidStart(void* config_utf8, int config_len, void** out_utf8, int* out_len);
extern void goAndroidStop(void);
extern void goAndroidSetPolicy(void* policy_utf8, int policy_len);
extern int goAndroidPushFrame(int codec, int flags, int canvas_w, int canvas_h,
                              int screen_w, int screen_h, void* data, int data_len);
extern void goAndroidSetScreenSize(int screen_w, int screen_h);
extern void goAndroidGetStatus(void** out_utf8, int* out_len);
extern void goAndroidAdbPair(void* req_utf8, int req_len, void** out_utf8, int* out_len);
extern void goAndroidAdbConnect(void* req_utf8, int req_len, void** out_utf8, int* out_len);
extern void goAndroidAdbDisconnect(void);
extern void goAndroidAdbStatus(void* data_dir_utf8, int data_dir_len, void** out_utf8, int* out_len);

static JavaVM* g_vm = NULL;
static jclass g_bridge_cls = NULL;
static jclass g_byte_array_cls = NULL;
static jmethodID g_mid_on_event = NULL;
static jmethodID g_mid_on_stream_ctrl = NULL;
static jmethodID g_mid_on_req_keyframe = NULL;
static jmethodID g_mid_on_set_bitrate = NULL;
static jmethodID g_mid_on_screen_capture = NULL;
static jmethodID g_mid_on_desktop_input = NULL;

static int attach_env(JNIEnv** out_env, int* out_attached) {
    *out_env = NULL;
    *out_attached = 0;
    if (g_vm == NULL) return 0;
    jint rc = (*g_vm)->GetEnv(g_vm, (void**)out_env, JNI_VERSION_1_6);
    if (rc == JNI_OK) return 1;
    if (rc == JNI_EDETACHED) {
        if ((*g_vm)->AttachCurrentThread(g_vm, out_env, NULL) == JNI_OK) {
            *out_attached = 1;
            return 1;
        }
    }
    return 0;
}

static void detach_env(int did_attach) {
    if (did_attach && g_vm != NULL) {
        (*g_vm)->DetachCurrentThread(g_vm);
    }
}

static int clear_exception(JNIEnv* env) {
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
        return 1;
    }
    return 0;
}

// 将标准 UTF-8 字节序列转为 jbyteArray，彻底规避 JNI NewStringUTF 对 4 字节 UTF-8（Emoji）触发 ART SIGABRT。
static jbyteArray bytes_to_jbytearray(JNIEnv* env, const uint8_t* data, int len) {
    if (len < 0) len = 0;
    jbyteArray arr = (*env)->NewByteArray(env, (jsize)len);
    if (arr == NULL || clear_exception(env)) {
        if (arr) (*env)->DeleteLocalRef(env, arr);
        return NULL;
    }
    if (len > 0 && data != NULL) {
        (*env)->SetByteArrayRegion(env, arr, 0, (jsize)len, (const jbyte*)data);
        if (clear_exception(env)) {
            (*env)->DeleteLocalRef(env, arr);
            return NULL;
        }
    }
    return arr;
}

static uint8_t* dup_bytes(const char* s, int* out_len) {
    if (!s) {
        *out_len = 0;
        return NULL;
    }
    int n = (int)strlen(s);
    uint8_t* buf = (uint8_t*)malloc((size_t)n);
    if (!buf) {
        *out_len = 0;
        return NULL;
    }
    memcpy(buf, s, (size_t)n);
    *out_len = n;
    return buf;
}

static uint8_t* copy_jbytearray(JNIEnv* env, jbyteArray arr, int* out_len) {
    *out_len = 0;
    if (arr == NULL) return NULL;
    jsize n = (*env)->GetArrayLength(env, arr);
    if (clear_exception(env) || n <= 0) return NULL;
    uint8_t* buf = (uint8_t*)malloc((size_t)n);
    if (!buf) return NULL;
    (*env)->GetByteArrayRegion(env, arr, 0, n, (jbyte*)buf);
    if (clear_exception(env)) {
        free(buf);
        return NULL;
    }
    *out_len = (int)n;
    return buf;
}

JNIEXPORT jint JNICALL JNI_OnLoad(JavaVM* vm, void* reserved) {
    (void)reserved;
    g_vm = vm;
    JNIEnv* env = NULL;
    if ((*vm)->GetEnv(vm, (void**)&env, JNI_VERSION_1_6) != JNI_OK) {
        return JNI_ERR;
    }
    jclass localCls = (*env)->FindClass(env, "cn/kegechen/remoteassist/NativeBridge");
    if (localCls == NULL || clear_exception(env)) {
        return JNI_ERR;
    }
    g_bridge_cls = (jclass)(*env)->NewGlobalRef(env, localCls);
    (*env)->DeleteLocalRef(env, localCls);
    if (g_bridge_cls == NULL) {
        return JNI_ERR;
    }

    jclass localBaCls = (*env)->FindClass(env, "[B");
    if (localBaCls == NULL || clear_exception(env)) {
        return JNI_ERR;
    }
    g_byte_array_cls = (jclass)(*env)->NewGlobalRef(env, localBaCls);
    (*env)->DeleteLocalRef(env, localBaCls);
    if (g_byte_array_cls == NULL) {
        return JNI_ERR;
    }

    g_mid_on_event = (*env)->GetStaticMethodID(
        env, g_bridge_cls, "onNativeEventBytes", "([B[B)V");
    g_mid_on_stream_ctrl = (*env)->GetStaticMethodID(
        env, g_bridge_cls, "onNativeDesktopStreamControlBytes", "(ZIII[B)V");
    g_mid_on_req_keyframe = (*env)->GetStaticMethodID(
        env, g_bridge_cls, "onNativeRequestKeyframe", "()V");
    g_mid_on_set_bitrate = (*env)->GetStaticMethodID(
        env, g_bridge_cls, "onNativeSetVideoBitrate", "(I)V");
    g_mid_on_screen_capture = (*env)->GetStaticMethodID(
        env, g_bridge_cls, "onNativeScreenCapture", "(II[I)[B");
    g_mid_on_desktop_input = (*env)->GetStaticMethodID(
        env, g_bridge_cls, "onNativeDesktopInputBytes", "([BII[[B)I");

    if (clear_exception(env) || !g_mid_on_event || !g_mid_on_stream_ctrl ||
        !g_mid_on_req_keyframe || !g_mid_on_set_bitrate ||
        !g_mid_on_screen_capture || !g_mid_on_desktop_input) {
        return JNI_ERR;
    }
    return JNI_VERSION_1_6;
}

void jni_emit_event(const uint8_t* event_name, int event_name_len,
                    const uint8_t* data_json, int data_json_len) {
    JNIEnv* env = NULL;
    int attached = 0;
    if (!g_bridge_cls || !g_mid_on_event || !attach_env(&env, &attached)) return;
    jbyteArray jName = bytes_to_jbytearray(env, event_name, event_name_len);
    jbyteArray jData = bytes_to_jbytearray(env, data_json, data_json_len);
    if (jName != NULL && jData != NULL) {
        (*env)->CallStaticVoidMethod(env, g_bridge_cls, g_mid_on_event, jName, jData);
        clear_exception(env);
    }
    if (jName) (*env)->DeleteLocalRef(env, jName);
    if (jData) (*env)->DeleteLocalRef(env, jData);
    detach_env(attached);
}

void jni_desktop_stream_control(int active, int fps, int max_width, int quality,
                                const uint8_t* codec, int codec_len) {
    JNIEnv* env = NULL;
    int attached = 0;
    if (!g_bridge_cls || !g_mid_on_stream_ctrl || !attach_env(&env, &attached)) return;
    jbyteArray jCodec = bytes_to_jbytearray(env, codec, codec_len);
    if (jCodec != NULL) {
        (*env)->CallStaticVoidMethod(
            env, g_bridge_cls, g_mid_on_stream_ctrl,
            active ? JNI_TRUE : JNI_FALSE, (jint)fps, (jint)max_width, (jint)quality, jCodec);
        clear_exception(env);
        (*env)->DeleteLocalRef(env, jCodec);
    }
    detach_env(attached);
}

void jni_request_keyframe(void) {
    JNIEnv* env = NULL;
    int attached = 0;
    if (!g_bridge_cls || !g_mid_on_req_keyframe || !attach_env(&env, &attached)) return;
    (*env)->CallStaticVoidMethod(env, g_bridge_cls, g_mid_on_req_keyframe);
    clear_exception(env);
    detach_env(attached);
}

void jni_set_video_bitrate(int bitrate_bps) {
    JNIEnv* env = NULL;
    int attached = 0;
    if (!g_bridge_cls || !g_mid_on_set_bitrate || !attach_env(&env, &attached)) return;
    (*env)->CallStaticVoidMethod(env, g_bridge_cls, g_mid_on_set_bitrate, (jint)bitrate_bps);
    clear_exception(env);
    detach_env(attached);
}

int jni_screen_capture(int max_width, int quality, uint8_t** out_buf, int* out_len,
                       int* out_w, int* out_h, int* out_sw, int* out_sh,
                       uint8_t** out_err, int* out_err_len) {
    *out_buf = NULL;
    *out_len = 0;
    *out_w = 0;
    *out_h = 0;
    *out_sw = 0;
    *out_sh = 0;
    *out_err = NULL;
    *out_err_len = 0;

    JNIEnv* env = NULL;
    int attached = 0;
    if (!g_bridge_cls || !g_mid_on_screen_capture || !attach_env(&env, &attached)) {
        *out_err = dup_bytes("jni not initialized", out_err_len);
        return 0;
    }

    jintArray metaArr = (*env)->NewIntArray(env, 4);
    if (metaArr == NULL || clear_exception(env)) {
        if (metaArr) (*env)->DeleteLocalRef(env, metaArr);
        detach_env(attached);
        *out_err = dup_bytes("alloc meta array failed", out_err_len);
        return 0;
    }

    jbyteArray jpegArr = (jbyteArray)(*env)->CallStaticObjectMethod(
        env, g_bridge_cls, g_mid_on_screen_capture, (jint)max_width, (jint)quality, metaArr);
    if (clear_exception(env)) {
        (*env)->DeleteLocalRef(env, metaArr);
        if (jpegArr) (*env)->DeleteLocalRef(env, jpegArr);
        detach_env(attached);
        *out_err = dup_bytes("screen capture java exception", out_err_len);
        return 0;
    }

    jint meta[4] = {0, 0, 0, 0};
    (*env)->GetIntArrayRegion(env, metaArr, 0, 4, meta);
    clear_exception(env);
    (*env)->DeleteLocalRef(env, metaArr);

    int ok = 0;
    if (jpegArr != NULL) {
        int n = 0;
        uint8_t* buf = copy_jbytearray(env, jpegArr, &n);
        (*env)->DeleteLocalRef(env, jpegArr);
        if (buf != NULL && n > 0) {
            *out_buf = buf;
            *out_len = n;
            *out_w = (int)meta[0];
            *out_h = (int)meta[1];
            *out_sw = (int)meta[2];
            *out_sh = (int)meta[3];
            ok = 1;
        } else {
            if (buf) free(buf);
            *out_err = dup_bytes("desktop_disabled: empty jpeg capture", out_err_len);
        }
    } else {
        *out_err = dup_bytes("desktop_disabled: screen capture unavailable", out_err_len);
    }

    detach_env(attached);
    return ok;
}

int jni_desktop_input(const uint8_t* events_json, int events_len, int screen_w, int screen_h,
                      uint8_t** out_err, int* out_err_len) {
    *out_err = NULL;
    *out_err_len = 0;
    JNIEnv* env = NULL;
    int attached = 0;
    if (!g_bridge_cls || !g_byte_array_cls || !g_mid_on_desktop_input || !attach_env(&env, &attached)) {
        *out_err = dup_bytes("jni not initialized", out_err_len);
        return -1;
    }

    jbyteArray jEvents = bytes_to_jbytearray(env, events_json, events_len);
    if (jEvents == NULL) {
        detach_env(attached);
        *out_err = dup_bytes("alloc events byte array failed", out_err_len);
        return -1;
    }

    jobjectArray errOut = (*env)->NewObjectArray(env, 1, g_byte_array_cls, NULL);
    if (errOut == NULL || clear_exception(env)) {
        (*env)->DeleteLocalRef(env, jEvents);
        if (errOut) (*env)->DeleteLocalRef(env, errOut);
        detach_env(attached);
        *out_err = dup_bytes("alloc errOut array failed", out_err_len);
        return -1;
    }

    jint applied = (*env)->CallStaticIntMethod(
        env, g_bridge_cls, g_mid_on_desktop_input, jEvents, (jint)screen_w, (jint)screen_h, errOut);
    if (clear_exception(env)) {
        applied = -1;
        *out_err = dup_bytes("desktop input java exception", out_err_len);
    } else if (applied < 0) {
        jbyteArray jErr = (jbyteArray)(*env)->GetObjectArrayElement(env, errOut, 0);
        if (!clear_exception(env) && jErr != NULL) {
            *out_err = copy_jbytearray(env, jErr, out_err_len);
            (*env)->DeleteLocalRef(env, jErr);
        }
    }

    (*env)->DeleteLocalRef(env, jEvents);
    (*env)->DeleteLocalRef(env, errOut);
    detach_env(attached);
    return (int)applied;
}

// ---------- Java -> Go JNI 导出函数（全量使用标准 UTF-8 byte[]） ----------

JNIEXPORT jbyteArray JNICALL
Java_cn_kegechen_remoteassist_NativeBridge_nativeStartBytes(JNIEnv* env, jclass cls, jbyteArray configUtf8) {
    (void)cls;
    int cfgLen = 0;
    uint8_t* cfgBuf = copy_jbytearray(env, configUtf8, &cfgLen);
    void* outBuf = NULL;
    int outLen = 0;
    goAndroidStart((void*)cfgBuf, cfgLen, &outBuf, &outLen);
    if (cfgBuf) free(cfgBuf);
    jbyteArray out = bytes_to_jbytearray(env, (const uint8_t*)outBuf, outLen);
    if (outBuf) free(outBuf);
    return out;
}

JNIEXPORT void JNICALL
Java_cn_kegechen_remoteassist_NativeBridge_nativeStop(JNIEnv* env, jclass cls) {
    (void)env;
    (void)cls;
    goAndroidStop();
}

JNIEXPORT void JNICALL
Java_cn_kegechen_remoteassist_NativeBridge_nativeSetPolicyBytes(JNIEnv* env, jclass cls, jbyteArray policyUtf8) {
    (void)cls;
    int len = 0;
    uint8_t* buf = copy_jbytearray(env, policyUtf8, &len);
    if (buf != NULL && len > 0) {
        goAndroidSetPolicy((void*)buf, len);
    }
    if (buf) free(buf);
}

JNIEXPORT jboolean JNICALL
Java_cn_kegechen_remoteassist_NativeBridge_nativePushFrame(
    JNIEnv* env, jclass cls, jint codec, jint flags,
    jint canvasW, jint canvasH, jint screenW, jint screenH, jbyteArray payload) {
    (void)cls;
    if (payload == NULL) return JNI_FALSE;
    jsize len = (*env)->GetArrayLength(env, payload);
    if (clear_exception(env) || len <= 0) return JNI_FALSE;
    jbyte* ptr = (*env)->GetByteArrayElements(env, payload, NULL);
    if (clear_exception(env) || ptr == NULL) return JNI_FALSE;
    int ok = goAndroidPushFrame(
        (int)codec, (int)flags, (int)canvasW, (int)canvasH,
        (int)screenW, (int)screenH, (void*)ptr, (int)len);
    (*env)->ReleaseByteArrayElements(env, payload, ptr, JNI_ABORT);
    clear_exception(env);
    return ok ? JNI_TRUE : JNI_FALSE;
}

JNIEXPORT void JNICALL
Java_cn_kegechen_remoteassist_NativeBridge_nativeSetScreenSize(
    JNIEnv* env, jclass cls, jint screenW, jint screenH) {
    (void)env;
    (void)cls;
    goAndroidSetScreenSize((int)screenW, (int)screenH);
}

JNIEXPORT jbyteArray JNICALL
Java_cn_kegechen_remoteassist_NativeBridge_nativeGetStatusBytes(JNIEnv* env, jclass cls) {
    (void)cls;
    void* outBuf = NULL;
    int outLen = 0;
    goAndroidGetStatus(&outBuf, &outLen);
    jbyteArray out = bytes_to_jbytearray(env, (const uint8_t*)outBuf, outLen);
    if (outBuf) free(outBuf);
    return out;
}

JNIEXPORT jbyteArray JNICALL
Java_cn_kegechen_remoteassist_NativeBridge_nativeAdbPairBytes(JNIEnv* env, jclass cls, jbyteArray reqUtf8) {
    (void)cls;
    int reqLen = 0;
    uint8_t* reqBuf = copy_jbytearray(env, reqUtf8, &reqLen);
    void* outBuf = NULL;
    int outLen = 0;
    goAndroidAdbPair((void*)reqBuf, reqLen, &outBuf, &outLen);
    if (reqBuf) free(reqBuf);
    jbyteArray out = bytes_to_jbytearray(env, (const uint8_t*)outBuf, outLen);
    if (outBuf) free(outBuf);
    return out;
}

JNIEXPORT jbyteArray JNICALL
Java_cn_kegechen_remoteassist_NativeBridge_nativeAdbConnectBytes(JNIEnv* env, jclass cls, jbyteArray reqUtf8) {
    (void)cls;
    int reqLen = 0;
    uint8_t* reqBuf = copy_jbytearray(env, reqUtf8, &reqLen);
    void* outBuf = NULL;
    int outLen = 0;
    goAndroidAdbConnect((void*)reqBuf, reqLen, &outBuf, &outLen);
    if (reqBuf) free(reqBuf);
    jbyteArray out = bytes_to_jbytearray(env, (const uint8_t*)outBuf, outLen);
    if (outBuf) free(outBuf);
    return out;
}

JNIEXPORT void JNICALL
Java_cn_kegechen_remoteassist_NativeBridge_nativeAdbDisconnect(JNIEnv* env, jclass cls) {
    (void)env;
    (void)cls;
    goAndroidAdbDisconnect();
}

JNIEXPORT jbyteArray JNICALL
Java_cn_kegechen_remoteassist_NativeBridge_nativeAdbStatusBytes(JNIEnv* env, jclass cls, jbyteArray dataDirUtf8) {
    (void)cls;
    int dirLen = 0;
    uint8_t* dirBuf = copy_jbytearray(env, dataDirUtf8, &dirLen);
    void* outBuf = NULL;
    int outLen = 0;
    goAndroidAdbStatus((void*)dirBuf, dirLen, &outBuf, &outLen);
    if (dirBuf) free(dirBuf);
    jbyteArray out = bytes_to_jbytearray(env, (const uint8_t*)outBuf, outLen);
    if (outBuf) free(outBuf);
    return out;
}
