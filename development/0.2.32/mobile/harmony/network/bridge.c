#include <napi/native_api.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

extern char *DirectDeskPhoneStart(char *, char *, int64_t);
extern char *DirectDeskPhoneOpen(char *);
extern char *DirectDeskPhonePaths(void);
extern char *DirectDeskPhoneStreamPath(char *, int32_t);
extern char *DirectDeskPhoneSendFile(char *, int, char *);
extern char *DirectDeskPhoneFileStatus(char *);
extern void DirectDeskPhoneCancelFile(char *);
extern char *DirectDeskPhonePollFile(char *);
extern char *DirectDeskPhoneReceiveFile(char *, char *);
extern void DirectDeskPhoneDeclineFile(char *, char *);
extern void DirectDeskPhoneStop(void);
extern void DirectDeskPhoneFree(char *);

enum Operation { START, OPEN, STOP, PATHS, STREAM_PATH, SEND_FILE, FILE_STATUS, CANCEL_FILE, POLL_FILE, RECEIVE_FILE, DECLINE_FILE };
typedef struct {
    enum Operation op;
    napi_async_work work;
    napi_deferred deferred;
    char *first, *token, *name, *result;
    int64_t until;
    int32_t fd, player_rtt;
} Request;

static char *read_string(napi_env env, napi_value value, size_t max) {
    size_t len, copied;
    if (napi_get_value_string_utf8(env, value, NULL, 0, &len) != napi_ok || len == 0 || len > max) return NULL;
    char *s = malloc(len + 1);
    if (s && napi_get_value_string_utf8(env, value, s, len + 1, &copied) == napi_ok && copied == len && !memchr(s, 0, len)) return s;
    free(s);
    return NULL;
}
static void release(Request *r) {
    if (r->token) {
        volatile char *bytes = r->token;
        size_t size = strlen(r->token);
        while (size--) *bytes++ = 0;
        free(r->token);
    }
    free(r->first);
    free(r->name);
    if (r->result) DirectDeskPhoneFree(r->result);
    free(r);
}
static void execute(napi_env env, void *data) {
    Request *r = data;
    switch (r->op) {
        case START: r->result = DirectDeskPhoneStart(r->first, r->token, r->until); break;
        case OPEN:  r->result = DirectDeskPhoneOpen(r->first); break;
        case STOP:  DirectDeskPhoneStop(); break;
        case PATHS: r->result = DirectDeskPhonePaths(); break;
        case STREAM_PATH: r->result = DirectDeskPhoneStreamPath(r->first, r->player_rtt); break;
        case SEND_FILE: r->result = DirectDeskPhoneSendFile(r->first, r->fd, r->name); break;
        case FILE_STATUS: r->result = DirectDeskPhoneFileStatus(r->first); break;
        case CANCEL_FILE: DirectDeskPhoneCancelFile(r->first); break;
        case POLL_FILE: r->result = DirectDeskPhonePollFile(r->first); break;
        case RECEIVE_FILE: r->result = DirectDeskPhoneReceiveFile(r->first, r->name); break;
        case DECLINE_FILE: DirectDeskPhoneDeclineFile(r->first, r->name); break;
    }
}
static void complete(napi_env env, napi_status status, void *data) {
    Request *r = data;
    napi_value value;
    const char *result = "!network-start";
    if (status == napi_ok) {
        if (r->result) result = r->result;
        else if (r->op == STOP || r->op == CANCEL_FILE || r->op == DECLINE_FILE) result = "";
    }
    if (napi_create_string_utf8(env, result, NAPI_AUTO_LENGTH, &value) == napi_ok) napi_resolve_deferred(env, r->deferred, value);
    napi_delete_async_work(env, r->work);
    release(r);
}
static napi_value submit(napi_env env, napi_callback_info info) {
    napi_value args[3], label, promise;
    size_t count = 3;
    void *op;
    if (napi_get_cb_info(env, info, &count, args, NULL, &op) != napi_ok) return NULL;
    Request *r = calloc(1, sizeof(*r));
    if (!r) { napi_throw_error(env, NULL, "network-start"); return NULL; }
    r->op = (enum Operation)(intptr_t)op;
    if (r->op == START && count == 3) {
        r->first = read_string(env, args[0], 4096);
        r->token = read_string(env, args[1], 32768);
        if (!r->first || !r->token || napi_get_value_int64(env, args[2], &r->until) != napi_ok) goto invalid;
    } else if (r->op == STREAM_PATH && count == 2) {
        r->first = read_string(env, args[0], 256);
        if (!r->first || napi_get_value_int32(env, args[1], &r->player_rtt) != napi_ok ||
            r->player_rtt < 0 || r->player_rtt > 60000) goto invalid;
    } else if ((r->op == OPEN || r->op == FILE_STATUS || r->op == CANCEL_FILE || r->op == POLL_FILE) && count == 1) {
        if (!(r->first = read_string(env, args[0], 256))) goto invalid;
    } else if ((r->op == RECEIVE_FILE || r->op == DECLINE_FILE) && count == 2) {
        r->first = read_string(env, args[0], 256);
        r->name = read_string(env, args[1], 64);
        if (!r->first || !r->name) goto invalid;
    } else if (r->op == SEND_FILE && count == 3) {
        r->first = read_string(env, args[0], 256);
        r->name = read_string(env, args[2], 1020);
        if (!r->first || !r->name || napi_get_value_int32(env, args[1], &r->fd) != napi_ok || r->fd < 0) goto invalid;
    } else if ((r->op != STOP && r->op != PATHS) || count != 0) goto invalid;
    if (napi_create_string_utf8(env, "DirectDeskNetwork", NAPI_AUTO_LENGTH, &label) != napi_ok ||
        napi_create_promise(env, &r->deferred, &promise) != napi_ok ||
        napi_create_async_work(env, NULL, label, execute, complete, r, &r->work) != napi_ok ||
        napi_queue_async_work(env, r->work) != napi_ok) goto invalid;
    return promise;
invalid:
    if (r->work) napi_delete_async_work(env, r->work);
    release(r);
    napi_throw_error(env, NULL, "invalid network request");
    return NULL;
}
static napi_value init(napi_env env, napi_value exports) {
    napi_property_descriptor api[] = {
        {.utf8name="start", .method=submit, .data=(void *)(intptr_t)START},
        {.utf8name="open", .method=submit, .data=(void *)(intptr_t)OPEN},
        {.utf8name="paths", .method=submit, .data=(void *)(intptr_t)PATHS},
        {.utf8name="streamPath", .method=submit, .data=(void *)(intptr_t)STREAM_PATH},
        {.utf8name="stop", .method=submit, .data=(void *)(intptr_t)STOP},
        {.utf8name="sendFile", .method=submit, .data=(void *)(intptr_t)SEND_FILE},
        {.utf8name="fileStatus", .method=submit, .data=(void *)(intptr_t)FILE_STATUS},
        {.utf8name="cancelFile", .method=submit, .data=(void *)(intptr_t)CANCEL_FILE},
        {.utf8name="pollFile", .method=submit, .data=(void *)(intptr_t)POLL_FILE},
        {.utf8name="receiveFile", .method=submit, .data=(void *)(intptr_t)RECEIVE_FILE},
        {.utf8name="declineFile", .method=submit, .data=(void *)(intptr_t)DECLINE_FILE}
    };
    return napi_define_properties(env, exports, sizeof(api) / sizeof(*api), api) == napi_ok ? exports : NULL;
}
static napi_module module = {.nm_version=1, .nm_register_func=init, .nm_modname="directdesk_wireless"};
__attribute__((constructor)) static void register_module(void) { napi_module_register(&module); }

