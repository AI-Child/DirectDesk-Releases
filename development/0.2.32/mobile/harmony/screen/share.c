#define _POSIX_C_SOURCE 200809L
#include "encoder.h"
#include "progress.h"
#ifdef DD_SHARE_LOG
#include <hilog/log.h>
#endif
#include <napi/native_api.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

extern uint64_t DirectDeskPhoneVideoPrepare(char *peerID, char *invitation);
extern char *DirectDeskPhoneVideoInvitation(char *peerID);
extern void DirectDeskPhoneFree(char *value);
extern int DirectDeskPhoneVideoApprove(uint64_t id);
extern int DirectDeskPhoneVideoEnableTouch(uint64_t id);
extern int DirectDeskPhoneVideoPollTouch(uint64_t id, uint16_t *out);
extern int DirectDeskPhoneVideoFrame(uint64_t id, const uint8_t *data, size_t size, int config, int keyframe);
extern void DirectDeskPhoneVideoStop(uint64_t id);
extern uint32_t DirectDeskPhoneVideoStatus(uint64_t id);
extern int DirectDeskPhoneVideoProgress(uint64_t id, uint32_t *pictures, uint32_t *written);

enum ShareStatus { ShareWaiting = 1, ShareConnecting, ShareLive, ShareStopped, ShareFailed, SharePreparingPicture };

typedef struct ScreenShare {
    uint64_t id;
    DDPhoneEncoder *encoder;
    pthread_t monitor;
    bool monitoring;
    bool boardInput;
    atomic_bool captureFailed;
    atomic_bool wrotePicture;
} ScreenShare;

typedef struct PrepareRequest {
    napi_async_work work;
    napi_deferred result;
    uint64_t generation;
    uint64_t id;
    char peer[257];
    char invitation[33];
} PrepareRequest;

typedef struct InvitationPoll {
    napi_async_work work;
    napi_deferred result;
    char peer[257];
    char *invitation;
} InvitationPoll;

// These references are read only on the ArkTS thread. Callbacks hold their
// own share pointer until the monitor has stopped and released the encoder.
static ScreenShare *current;
static uint64_t generation;
static bool preparing;

static void onVideo(void *context, const uint8_t *data, size_t size, bool config, bool keyframe)
{
    ScreenShare *share = context;
    DirectDeskPhoneVideoFrame(share->id, data, size, config, keyframe);
}

static void onState(void *context, DDPhoneVideoState state, int32_t error)
{
    ScreenShare *share = context;
    if (state == DD_VIDEO_ACTIVE) {
        if (!DirectDeskPhoneVideoApprove(share->id)) atomic_store(&share->captureFailed, true);
    } else if (state == DD_VIDEO_ENDED) {
        if (error != 0) atomic_store(&share->captureFailed, true);
        DirectDeskPhoneVideoStop(share->id);
    }
}

static void *monitor(void *context)
{
    ScreenShare *share = context;
    const struct timespec pause = { .tv_nsec = 100000000 };
    struct timespec started;
    DDFrameProgress progress = {0};
#ifdef DD_SHARE_LOG
    uint32_t previous = 0;
    uint64_t nextReport = 0;
#endif
    clock_gettime(CLOCK_MONOTONIC, &started);
    for (;;) {
        const uint32_t state = DirectDeskPhoneVideoStatus(share->id);
#ifdef DD_SHARE_LOG
        if (previous != state) {
            OH_LOG_Print(LOG_APP, LOG_INFO, 0, "DirectDeskShare", "transport state=%{public}u", state);
            previous = state;
        }
#endif
        if (state >= ShareStopped || atomic_load(&share->captureFailed)) break;
        struct timespec now;
        clock_gettime(CLOCK_MONOTONIC, &now);
        const uint64_t nowMs = (uint64_t)now.tv_sec * 1000 + now.tv_nsec / 1000000;
        uint32_t pictures = 0, written = 0;
        const bool missing = state == ShareLive &&
            DirectDeskPhoneVideoProgress(share->id, &pictures, &written);
        atomic_store(&share->wrotePicture, written != 0);
        if (DDNeedSync(&progress, missing, pictures, nowMs)) {
            DDPhoneEncoderRequestSync(share->encoder);
        }
#ifdef DD_SHARE_LOG
        if (state == ShareLive && nowMs >= nextReport) {
#ifdef DD_SHARE_INPUT_TRACE
            uint32_t requests, errors;
            const bool traced = DDPhoneEncoderInputStats(share->encoder, &requests, &errors);
            OH_LOG_Print(LOG_APP, LOG_INFO, 0, "DirectDeskShare",
                "surfaceTrace=%{public}d requests=%{public}u errors=%{public}u encoded=%{public}u written=%{public}u needSync=%{public}d",
                (int)traced, requests, errors, pictures, written, (int)missing);
#else
            OH_LOG_Print(LOG_APP, LOG_INFO, 0, "DirectDeskShare",
                "encoded=%{public}u written=%{public}u needSync=%{public}d", pictures, written, (int)missing);
#endif
            nextReport = nowMs + 2000;
        }
#endif
        if (state == ShareWaiting) {
            if (now.tv_sec - started.tv_sec >= 40) break;
        }
        nanosleep(&pause, NULL);
    }
    DirectDeskPhoneVideoStop(share->id);
    DDPhoneEncoderStop(share->encoder);
    return NULL;
}

static void closeShare(void *unused)
{
    (void)unused;
    ++generation;
    ScreenShare *share = current;
    current = NULL;
    if (!share) return;
    DirectDeskPhoneVideoStop(share->id);
    if (share->monitoring) pthread_join(share->monitor, NULL);
    else DDPhoneEncoderStop(share->encoder);
    free(share);
}

static napi_value boolean(napi_env env, bool value)
{
    napi_value result;
    return napi_get_boolean(env, value, &result) == napi_ok ? result : NULL;
}

static void prepareWork(napi_env env, void *data)
{
    (void)env;
    PrepareRequest *request = data;
    request->id = DirectDeskPhoneVideoPrepare(request->peer, request->invitation);
}

static bool readString(napi_env env, napi_value value, char *destination, size_t capacity, bool allowEmpty)
{
    size_t length, written;
    return napi_get_value_string_utf8(env, value, NULL, 0, &length) == napi_ok &&
        (allowEmpty || length > 0) && length < capacity &&
        napi_get_value_string_utf8(env, value, destination, capacity, &written) == napi_ok &&
        written == length && !memchr(destination, 0, length);
}

static void pollWork(napi_env env, void *data)
{
    (void)env;
    InvitationPoll *poll = data;
    poll->invitation = DirectDeskPhoneVideoInvitation(poll->peer);
}

static void polled(napi_env env, napi_status status, void *data)
{
    InvitationPoll *poll = data;
    napi_value result;
    const char *invitation = status == napi_ok && poll->invitation ? poll->invitation : "";
    if (napi_create_string_utf8(env, invitation, NAPI_AUTO_LENGTH, &result) == napi_ok)
        napi_resolve_deferred(env, poll->result, result);
    DirectDeskPhoneFree(poll->invitation);
    napi_delete_async_work(env, poll->work);
    free(poll);
}

static napi_value pollInvitation(napi_env env, napi_callback_info info)
{
    napi_value args[1], label, promise;
    size_t count = 1;
    if (napi_get_cb_info(env, info, &count, args, NULL, NULL) != napi_ok || count != 1) return NULL;
    InvitationPoll *poll = calloc(1, sizeof(*poll));
    if (!poll) return NULL;
    if (!readString(env, args[0], poll->peer, sizeof(poll->peer), false) ||
        napi_create_string_utf8(env, "DirectDeskScreenInvitation", NAPI_AUTO_LENGTH, &label) != napi_ok ||
        napi_create_promise(env, &poll->result, &promise) != napi_ok ||
        napi_create_async_work(env, NULL, label, pollWork, polled, poll, &poll->work) != napi_ok ||
        napi_queue_async_work(env, poll->work) != napi_ok) {
        if (poll->work) napi_delete_async_work(env, poll->work);
        free(poll);
        napi_throw_error(env, NULL, "screen-invitation-check-failed");
        return NULL;
    }
    return promise;
}

static void prepared(napi_env env, napi_status status, void *data)
{
    PrepareRequest *request = data;
    preparing = false;
    bool ready = false;
    if (status == napi_ok && request->id != 0 && request->generation == generation && !current) {
        current = calloc(1, sizeof(*current));
        if (current) {
            current->id = request->id;
            atomic_init(&current->captureFailed, false);
            atomic_init(&current->wrotePicture, false);
            ready = true;
        }
    }
    if (!ready && request->id != 0) DirectDeskPhoneVideoStop(request->id);
    napi_value result = boolean(env, ready);
    if (result) napi_resolve_deferred(env, request->result, result);
    napi_delete_async_work(env, request->work);
    free(request);
}

static napi_value prepare(napi_env env, napi_callback_info info)
{
    napi_value args[2], label, promise;
    size_t count = 2;
    if (napi_get_cb_info(env, info, &count, args, NULL, NULL) != napi_ok || count != 2) return NULL;
    if (preparing || current) {
        napi_throw_error(env, NULL, "screen-share-busy");
        return NULL;
    }
    PrepareRequest *request = calloc(1, sizeof(*request));
    if (!request) return NULL;
    request->generation = generation;
    if (!readString(env, args[0], request->peer, sizeof(request->peer), false) ||
        !readString(env, args[1], request->invitation, sizeof(request->invitation), true) ||
        napi_create_string_utf8(env, "DirectDeskScreenShare", NAPI_AUTO_LENGTH, &label) != napi_ok ||
        napi_create_promise(env, &request->result, &promise) != napi_ok ||
        napi_create_async_work(env, NULL, label, prepareWork, prepared, request, &request->work) != napi_ok ||
        napi_queue_async_work(env, request->work) != napi_ok) {
        if (request->work) napi_delete_async_work(env, request->work);
        free(request);
        napi_throw_error(env, NULL, "screen-share-prepare-failed");
        return NULL;
    }
    preparing = true;
    return promise;
}

static napi_value start(napi_env env, napi_callback_info info)
{
    napi_value args[3];
    size_t count = 3;
    bool boardInput = false;
    int32_t width, height;
    if (!current || current->encoder || napi_get_cb_info(env, info, &count, args, NULL, NULL) != napi_ok || count != 3 ||
        napi_get_value_bool(env, args[2], &boardInput) != napi_ok ||
        napi_get_value_int32(env, args[0], &width) != napi_ok || napi_get_value_int32(env, args[1], &height) != napi_ok ||
        width < 2 || width > 1920 || height < 2 || height > 1920 || width % 2 != 0 || height % 2 != 0) {
        return boolean(env, false);
    }
    // This option is selected locally for a single, verified invitation.
    // It authorizes only the board below, never device-wide input.
    if (boardInput && !DirectDeskPhoneVideoEnableTouch(current->id)) return boolean(env, false);
    current->boardInput = boardInput;
    current->encoder = DDPhoneEncoderStart(width, height, 30, 3000000, onVideo, onState, current);
    if (!current->encoder || pthread_create(&current->monitor, NULL, monitor, current) != 0) {
        closeShare(NULL);
        return boolean(env, false);
    }
    current->monitoring = true;
    return boolean(env, true);
}

static napi_value takeBoardGesture(napi_env env, napi_callback_info info)
{
    (void)info;
    napi_value result;
    uint16_t values[5];
    if (!current || !current->boardInput || !current->monitoring ||
        atomic_load(&current->captureFailed) || !atomic_load(&current->wrotePicture) ||
        !DirectDeskPhoneVideoPollTouch(current->id, values)) {
        return napi_get_undefined(env, &result) == napi_ok ? result : NULL;
    }
    if (napi_create_array_with_length(env, 5, &result) != napi_ok) return NULL;
    for (uint32_t i = 0; i < 5; ++i) {
        napi_value field;
        if (napi_create_uint32(env, values[i], &field) != napi_ok ||
            napi_set_element(env, result, i, field) != napi_ok) return NULL;
    }
    return result;
}

static napi_value stop(napi_env env, napi_callback_info info)
{
    (void)info;
    closeShare(NULL);
    napi_value value;
    return napi_get_undefined(env, &value) == napi_ok ? value : NULL;
}

static napi_value state(napi_env env, napi_callback_info info)
{
    (void)info;
    napi_value value;
    uint32_t status = ShareStopped;
    if (current) {
        status = atomic_load(&current->captureFailed) ? ShareFailed : DirectDeskPhoneVideoStatus(current->id);
        if (status == ShareLive && !atomic_load(&current->wrotePicture)) status = SharePreparingPicture;
    }
    return napi_create_uint32(env, status, &value) == napi_ok ? value : NULL;
}

static napi_value init(napi_env env, napi_value exports)
{
    const napi_property_descriptor functions[] = {
        {.utf8name = "prepare", .method = prepare}, {.utf8name = "start", .method = start},
        {.utf8name = "pollInvitation", .method = pollInvitation},
        {.utf8name = "takeBoardGesture", .method = takeBoardGesture},
        {.utf8name = "stop", .method = stop}, {.utf8name = "state", .method = state},
    };
    if (napi_add_env_cleanup_hook(env, closeShare, NULL) != napi_ok ||
        napi_define_properties(env, exports, sizeof(functions) / sizeof(functions[0]), functions) != napi_ok) return NULL;
    return exports;
}

static napi_module module = {.nm_version = 1, .nm_register_func = init, .nm_modname = "directdesk_screen_share"};
__attribute__((constructor)) static void registerModule(void) { napi_module_register(&module); }
