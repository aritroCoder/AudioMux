//go:build android

#include <jni.h>
#include <stdlib.h>
#include <string.h>
#include "_cgo_export.h"

static JavaVM *vm;
static jclass bridge;
static jmethodID dispatch;

JNIEXPORT jint JNICALL JNI_OnLoad(JavaVM *java_vm, void *reserved) {
    vm = java_vm;
    return JNI_VERSION_1_6;
}

JNIEXPORT jstring JNICALL
Java_io_github_aritrocoder_audiomux_NativeBridge_start(JNIEnv *env, jclass cls, jstring dir) {
    if (!bridge) {
        bridge = (*env)->NewGlobalRef(env, cls);
        dispatch = (*env)->GetStaticMethodID(env, cls, "dispatch", "(II[B)[B");
        if (!bridge || !dispatch) return NULL;
    }
    const char *path = (*env)->GetStringUTFChars(env, dir, NULL);
    if (!path) return NULL;
    char *url = AMStart((char *)path);
    (*env)->ReleaseStringUTFChars(env, dir, path);
    jstring result = (*env)->NewStringUTF(env, url);
    free(url);
    return result;
}

JNIEXPORT void JNICALL
Java_io_github_aritrocoder_audiomux_NativeBridge_pause(JNIEnv *env, jclass cls) { AMPause(); }

JNIEXPORT void JNICALL
Java_io_github_aritrocoder_audiomux_NativeBridge_resume(JNIEnv *env, jclass cls) { AMResume(); }

JNIEXPORT jboolean JNICALL
Java_io_github_aritrocoder_audiomux_NativeBridge_busy(JNIEnv *env, jclass cls) { return AMBusy() ? JNI_TRUE : JNI_FALSE; }

// Go's worker threads need their own JNIEnv. Detach only threads we attached,
// and free every local reference even when Java throws (e.g. permission revoked).
int am_call(int op, int id, const void *input, int input_len,
            void **output, int *output_len, char **error) {
    JNIEnv *env = NULL;
    int attached = 0, result = -1;
    if (!vm || !bridge || !dispatch) return -1;
    jint state = (*vm)->GetEnv(vm, (void **)&env, JNI_VERSION_1_6);
    if (state == JNI_EDETACHED) {
        if ((*vm)->AttachCurrentThread(vm, &env, NULL) != JNI_OK) return -1;
        attached = 1;
    } else if (state != JNI_OK) return -1;
    if ((*env)->PushLocalFrame(env, 16) < 0) {
        (*env)->ExceptionClear(env);
        goto done;
    }
    jbyteArray in = (*env)->NewByteArray(env, input_len);
    if (!in) goto failure;
    if (input_len) (*env)->SetByteArrayRegion(env, in, 0, input_len, input);
    if ((*env)->ExceptionCheck(env)) goto failure;
    jbyteArray out = (*env)->CallStaticObjectMethod(env, bridge, dispatch, op, id, in);
    if ((*env)->ExceptionCheck(env) || !out) goto failure;
    *output_len = (*env)->GetArrayLength(env, out);
    if (*output_len) {
        *output = malloc(*output_len);
        if (!*output) goto failure;
        (*env)->GetByteArrayRegion(env, out, 0, *output_len, *output);
        if ((*env)->ExceptionCheck(env)) goto failure;
    }
    result = 0;
    goto pop;
failure:;
    jthrowable ex = (*env)->ExceptionOccurred(env);
    (*env)->ExceptionClear(env);
    if (ex) {
        jclass cls = (*env)->GetObjectClass(env, ex);
        jmethodID to_string = (*env)->GetMethodID(env, cls, "toString", "()Ljava/lang/String;");
        jstring message = to_string ? (*env)->CallObjectMethod(env, ex, to_string) : NULL;
        if (!(*env)->ExceptionCheck(env) && message) {
            const char *text = (*env)->GetStringUTFChars(env, message, NULL);
            if (text) {
                *error = strdup(text);
                (*env)->ReleaseStringUTFChars(env, message, text);
            }
        }
        (*env)->ExceptionClear(env);
    }
pop:
    (*env)->PopLocalFrame(env, NULL);
done:
    if (attached) (*vm)->DetachCurrentThread(vm);
    return result;
}
