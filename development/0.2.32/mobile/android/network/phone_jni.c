#include <jni.h>
#include <stdint.h>
#include <string.h>

extern char *DirectDeskPhoneStart(char *directory, char *access, int64_t until);
extern char *DirectDeskPhoneOpen(char *peer_id);
extern char *DirectDeskPhonePaths(void);
extern char *DirectDeskPhoneStreamPath(char *, int32_t);
extern void DirectDeskPhoneStop(void);
extern void DirectDeskPhoneFree(char *result);
extern char *DirectDeskPhoneSendFile(char *, int, char *);
extern char *DirectDeskPhoneFileStatus(char *);
extern void DirectDeskPhoneCancelFile(char *);
extern char *DirectDeskPhonePollFile(char *);
extern char *DirectDeskPhoneReceiveFile(char *, char *);
extern void DirectDeskPhoneDeclineFile(char *, char *);
extern uint64_t DirectDeskPhoneVideoPrepare(char *, char *);
extern char *DirectDeskPhoneVideoInvitation(char *);
extern int DirectDeskPhoneVideoApprove(uint64_t);
extern int DirectDeskPhoneVideoEnableTouch(uint64_t);
extern int DirectDeskPhoneVideoPollTouch(uint64_t, uint16_t *);
extern int DirectDeskPhoneVideoFrame(uint64_t, uint8_t *, size_t, int, int);
extern uint32_t DirectDeskPhoneVideoStatus(uint64_t);
extern int DirectDeskPhoneVideoProgress(uint64_t, uint32_t *, uint32_t *);
extern void DirectDeskPhoneVideoStop(uint64_t);

static jstring return_result(JNIEnv *env, char *result) {
    if (!result) {
        return NULL;
    }
    jstring value = (*env)->NewStringUTF(env, result);
    DirectDeskPhoneFree(result);
    return value;
}

JNIEXPORT jstring JNICALL Java_com_directdesk_network_PhoneNetwork_start(
    JNIEnv *env, jclass type, jstring directory, jstring access, jlong until) {
    (void)type;
    if (!directory || !access) {
        return (*env)->NewStringUTF(env, "!reauth");
    }
    const char *dir = (*env)->GetStringUTFChars(env, directory, NULL);
    if (!dir) {
        return NULL;
    }
    const char *token = (*env)->GetStringUTFChars(env, access, NULL);
    if (!token) {
        (*env)->ReleaseStringUTFChars(env, directory, dir);
        return NULL;
    }
    char *result = DirectDeskPhoneStart((char *)dir, (char *)token, (int64_t)until);
    (*env)->ReleaseStringUTFChars(env, access, token);
    (*env)->ReleaseStringUTFChars(env, directory, dir);
    return return_result(env, result);
}

JNIEXPORT jstring JNICALL Java_com_directdesk_network_PhoneNetwork_open(
    JNIEnv *env, jclass type, jstring peer_id) {
    (void)type;
    if (!peer_id) {
        return (*env)->NewStringUTF(env, "!peer-identity");
    }
    const char *id = (*env)->GetStringUTFChars(env, peer_id, NULL);
    if (!id) {
        return NULL;
    }
    char *result = DirectDeskPhoneOpen((char *)id);
    (*env)->ReleaseStringUTFChars(env, peer_id, id);
    return return_result(env, result);
}

JNIEXPORT jstring JNICALL Java_com_directdesk_network_PhoneNetwork_paths(JNIEnv *env, jclass type) {
    (void)type;
    return return_result(env, DirectDeskPhonePaths());
}

JNIEXPORT jstring JNICALL Java_com_directdesk_network_PhoneNetwork_streamPath(
    JNIEnv *env, jclass type, jstring peer, jint player_rtt) {
    (void)type;
    if (!peer) return NULL;
    const char *id = (*env)->GetStringUTFChars(env, peer, NULL);
    if (!id) return NULL;
    char *result = DirectDeskPhoneStreamPath((char *)id, (int32_t)player_rtt);
    (*env)->ReleaseStringUTFChars(env, peer, id);
    return return_result(env, result);
}

JNIEXPORT void JNICALL Java_com_directdesk_network_PhoneNetwork_stop(JNIEnv *env, jclass type) {
    (void)env;
    (void)type;
    DirectDeskPhoneStop();
}

JNIEXPORT jstring JNICALL Java_com_directdesk_network_PhoneNetwork_sendFile(
    JNIEnv *env, jclass type, jstring peer, jint fd, jbyteArray name) {
    (void)type;
    if (!peer || !name || fd < 0) return NULL;
    jsize length = (*env)->GetArrayLength(env, name);
    if (length <= 0 || length > 1020) return NULL;
    char filename[1021];
    (*env)->GetByteArrayRegion(env, name, 0, length, (jbyte *)filename);
    if ((*env)->ExceptionCheck(env) || memchr(filename, 0, length)) return NULL;
    filename[length] = 0;
    const char *id = (*env)->GetStringUTFChars(env, peer, NULL);
    if (!id) return NULL;
    char *result = DirectDeskPhoneSendFile((char *)id, fd, filename);
    (*env)->ReleaseStringUTFChars(env, peer, id);
    return return_result(env, result);
}

JNIEXPORT jstring JNICALL Java_com_directdesk_network_PhoneNetwork_fileStatus(
    JNIEnv *env, jclass type, jstring peer) {
    (void)type;
    if (!peer) return NULL;
    const char *id = (*env)->GetStringUTFChars(env, peer, NULL);
    if (!id) return NULL;
    char *result = DirectDeskPhoneFileStatus((char *)id);
    (*env)->ReleaseStringUTFChars(env, peer, id);
    return return_result(env, result);
}

JNIEXPORT void JNICALL Java_com_directdesk_network_PhoneNetwork_cancelFile(
    JNIEnv *env, jclass type, jstring peer) {
    (void)type;
    if (!peer) return;
    const char *id = (*env)->GetStringUTFChars(env, peer, NULL);
    if (!id) return;
    DirectDeskPhoneCancelFile((char *)id);
    (*env)->ReleaseStringUTFChars(env, peer, id);
}

static jbyteArray result_bytes(JNIEnv *env, char *result) {
    if (!result) return NULL;
    jsize length = (jsize)strlen(result);
    jbyteArray array = (*env)->NewByteArray(env, length);
    if (array && length) (*env)->SetByteArrayRegion(env, array, 0, length, (jbyte *)result);
    DirectDeskPhoneFree(result);
    return array;
}

JNIEXPORT jbyteArray JNICALL Java_com_directdesk_network_PhoneNetwork_pollIncomingFile(
    JNIEnv *env, jclass type, jstring peer) {
    (void)type;
    if (!peer) return NULL;
    const char *id = (*env)->GetStringUTFChars(env, peer, NULL);
    if (!id) return NULL;
    char *result = DirectDeskPhonePollFile((char *)id);
    (*env)->ReleaseStringUTFChars(env, peer, id);
    return result_bytes(env, result);
}

static char *decide_incoming(JNIEnv *env, jstring peer, jstring offer, int accept) {
    if (!peer || !offer) return NULL;
    const char *id = (*env)->GetStringUTFChars(env, peer, NULL);
    if (!id) return NULL;
    const char *selected = (*env)->GetStringUTFChars(env, offer, NULL);
    char *result = NULL;
    if (selected) {
        if (accept) result = DirectDeskPhoneReceiveFile((char *)id, (char *)selected);
        else DirectDeskPhoneDeclineFile((char *)id, (char *)selected);
        (*env)->ReleaseStringUTFChars(env, offer, selected);
    }
    (*env)->ReleaseStringUTFChars(env, peer, id);
    return result;
}

JNIEXPORT jbyteArray JNICALL Java_com_directdesk_network_PhoneNetwork_receiveIncomingFile(
    JNIEnv *env, jclass type, jstring peer, jstring offer) {
    (void)type;
    return result_bytes(env, decide_incoming(env, peer, offer, 1));
}

JNIEXPORT void JNICALL Java_com_directdesk_network_PhoneNetwork_declineIncomingFile(
    JNIEnv *env, jclass type, jstring peer, jstring offer) {
    (void)type;
    decide_incoming(env, peer, offer, 0);
}

JNIEXPORT jlong JNICALL Java_com_directdesk_network_PhoneNetwork_prepareScreenShare(
    JNIEnv *env, jclass type, jstring peer, jstring invitation) {
    (void)type;
    if (!peer) return 0;
    const char *id = (*env)->GetStringUTFChars(env, peer, NULL);
    if (!id) return 0;
    const char *code = invitation ? (*env)->GetStringUTFChars(env, invitation, NULL) : NULL;
    uint64_t permit = invitation && !code ? 0 : DirectDeskPhoneVideoPrepare((char *)id, (char *)code);
    if (code) (*env)->ReleaseStringUTFChars(env, invitation, code);
    (*env)->ReleaseStringUTFChars(env, peer, id);
    return (jlong)permit;
}

JNIEXPORT jstring JNICALL Java_com_directdesk_network_PhoneNetwork_screenShareInvitation(
    JNIEnv *env, jclass type, jstring peer) {
    (void)type;
    if (!peer) return NULL;
    const char *id = (*env)->GetStringUTFChars(env, peer, NULL);
    if (!id) return NULL;
    char *invitation = DirectDeskPhoneVideoInvitation((char *)id);
    (*env)->ReleaseStringUTFChars(env, peer, id);
    return return_result(env, invitation);
}

JNIEXPORT jboolean JNICALL Java_com_directdesk_network_PhoneNetwork_approveScreenShare(
    JNIEnv *env, jclass type, jlong permit) {
    (void)env;
    (void)type;
    return DirectDeskPhoneVideoApprove((uint64_t)permit) ? JNI_TRUE : JNI_FALSE;
}

JNIEXPORT jboolean JNICALL Java_com_directdesk_network_PhoneNetwork_enableScreenTouch(
    JNIEnv *env, jclass type, jlong permit) {
    (void)env;
    (void)type;
    return DirectDeskPhoneVideoEnableTouch((uint64_t)permit) ? JNI_TRUE : JNI_FALSE;
}

JNIEXPORT jintArray JNICALL Java_com_directdesk_network_PhoneNetwork_takeScreenGesture(
    JNIEnv *env, jclass type, jlong permit) {
    (void)type;
    uint16_t values[5];
    if (!DirectDeskPhoneVideoPollTouch((uint64_t)permit, values)) return NULL;
    jint gesture[5] = {values[0], values[1], values[2], values[3], values[4]};
    jintArray result = (*env)->NewIntArray(env, 5);
    if (result) (*env)->SetIntArrayRegion(env, result, 0, 5, gesture);
    return result;
}

JNIEXPORT jboolean JNICALL Java_com_directdesk_network_PhoneNetwork_sendScreenFrame(
    JNIEnv *env, jclass type, jlong permit, jobject bytes, jint offset, jint size, jboolean config, jboolean keyframe) {
    (void)type;
    if (!bytes || offset < 0 || size <= 0) return JNI_FALSE;
    uint8_t *address = (*env)->GetDirectBufferAddress(env, bytes);
    jlong capacity = (*env)->GetDirectBufferCapacity(env, bytes);
    if (!address || capacity < (jlong)offset + (jlong)size) return JNI_FALSE;
    return DirectDeskPhoneVideoFrame((uint64_t)permit, address + offset, size, config, keyframe) ? JNI_TRUE : JNI_FALSE;
}

JNIEXPORT jint JNICALL Java_com_directdesk_network_PhoneNetwork_screenShareStatus(
    JNIEnv *env, jclass type, jlong permit) {
    (void)env;
    (void)type;
    return (jint)DirectDeskPhoneVideoStatus((uint64_t)permit);
}

JNIEXPORT jlong JNICALL Java_com_directdesk_network_PhoneNetwork_screenSyncDemand(
    JNIEnv *env, jclass type, jlong permit) {
    (void)env;
    (void)type;
    uint32_t pictures = 0, written = 0;
    return DirectDeskPhoneVideoProgress((uint64_t)permit, &pictures, &written) ? (jlong)pictures : -1;
}

JNIEXPORT void JNICALL Java_com_directdesk_network_PhoneNetwork_stopScreenShare(
    JNIEnv *env, jclass type, jlong permit) {
    (void)env;
    (void)type;
    DirectDeskPhoneVideoStop((uint64_t)permit);
}
