#include "encoder.h"
#ifdef DD_SHARE_LOG
#include <hilog/log.h>
#endif

#include <multimedia/player_framework/native_avbuffer.h>
#include <multimedia/player_framework/native_avcodec_videoencoder.h>
#include <multimedia/player_framework/native_avscreen_capture.h>
#include <native_window/external_window.h>
#include <pthread.h>
#include <stdbool.h>
#include <stdlib.h>
#include <string.h>
#ifdef DD_SHARE_INPUT_TRACE
#include <stdatomic.h>
#endif

enum { EARLY_CONFIG_LIMIT = 16 * 1024 };

struct DDPhoneEncoder {
    OH_AVCodec *codec;
    OH_AVScreenCapture *capture;
    OHNativeWindow *surface;
    pthread_mutex_t delivery;
    DDPhoneVideoState state;
    DDPhoneVideoPacket onPacket;
    DDPhoneVideoStatus onStatus;
    void *context;
    uint8_t *earlyConfig;
    size_t earlyConfigSize;
    bool submitted;
    bool encoding;
#ifdef DD_SHARE_INPUT_TRACE
    bool inputTrace;
    atomic_uint inputRequests;
    atomic_uint inputErrors;
#endif
};

#ifdef DD_SHARE_INPUT_TRACE
// Surface mode keeps raw frames inside the OS. Return each input slot immediately
// without reading any pixels or overriding encoding parameters.
static void surfaceInput(OH_AVCodec *codec, uint32_t index, OH_AVFormat *parameter, void *context)
{
    (void)parameter;
    DDPhoneEncoder *encoder = context;
    atomic_fetch_add_explicit(&encoder->inputRequests, 1, memory_order_relaxed);
    if (OH_VideoEncoder_PushInputParameter(codec, index) != AV_ERR_OK) {
        atomic_fetch_add_explicit(&encoder->inputErrors, 1, memory_order_relaxed);
    }
}

static void traceSurfaceInput(DDPhoneEncoder *encoder)
{
    atomic_init(&encoder->inputRequests, 0);
    atomic_init(&encoder->inputErrors, 0);
    encoder->inputTrace = OH_VideoEncoder_RegisterParameterCallback(encoder->codec, surfaceInput, encoder) == AV_ERR_OK;
}

bool DDPhoneEncoderInputStats(DDPhoneEncoder *encoder, uint32_t *requests, uint32_t *errors)
{
    *requests = atomic_load_explicit(&encoder->inputRequests, memory_order_relaxed);
    *errors = atomic_load_explicit(&encoder->inputErrors, memory_order_relaxed);
    return encoder->inputTrace;
}
#endif

void DDPhoneEncoderRequestSync(DDPhoneEncoder *encoder)
{
    pthread_mutex_lock(&encoder->delivery);
    OH_AVCodec *codec = encoder->state == DD_VIDEO_ACTIVE && encoder->encoding ? encoder->codec : NULL;
    pthread_mutex_unlock(&encoder->delivery);
    if (!codec) return;

    // Never replay pictures captured before the handshake. Call outside the
    // delivery lock because a codec may immediately invoke its callback.
    OH_AVFormat *options = OH_AVFormat_Create();
    if (!options) return;
    if (OH_AVFormat_SetIntValue(options, OH_MD_KEY_REQUEST_I_FRAME, 1)) {
        // Optional hint. Keep periodic keyframes on unsupported encoders.
        (void)OH_VideoEncoder_SetParameter(codec, options);
    }
    OH_AVFormat_Destroy(options);
}

// All state transitions and delivery use the same mutex. After an end
// notification no callback can publish another buffer from this session.
static void transition(DDPhoneEncoder *encoder, DDPhoneVideoState state, int32_t error)
{
    pthread_mutex_lock(&encoder->delivery);
    if (encoder->state != DD_VIDEO_ENDED && encoder->state != state) {
        encoder->state = state;
        encoder->onStatus(encoder->context, state, error);
        if (state == DD_VIDEO_ACTIVE && encoder->earlyConfigSize != 0) {
            encoder->onPacket(encoder->context, encoder->earlyConfig, encoder->earlyConfigSize, true, false);
        }
        free(encoder->earlyConfig);
        encoder->earlyConfig = NULL;
        encoder->earlyConfigSize = 0;
    }
    pthread_mutex_unlock(&encoder->delivery);
}

static void captureState(OH_AVScreenCapture *capture, OH_AVScreenCaptureStateCode state, void *context)
{
    (void)capture;
#ifdef DD_SHARE_LOG
    OH_LOG_Print(LOG_APP, LOG_INFO, 0, "DirectDeskShare", "capture state=%{public}d", (int)state);
#endif
    switch (state) {
        case OH_SCREEN_CAPTURE_STATE_STARTED:
            transition(context, DD_VIDEO_ACTIVE, 0);
            break;
        case OH_SCREEN_CAPTURE_STATE_CANCELED:
        case OH_SCREEN_CAPTURE_STATE_STOPPED_BY_USER:
        case OH_SCREEN_CAPTURE_STATE_INTERRUPTED_BY_OTHER:
        case OH_SCREEN_CAPTURE_STATE_STOPPED_BY_CALL:
        case OH_SCREEN_CAPTURE_STATE_STOPPED_BY_USER_SWITCHES:
        case OH_SCREEN_CAPTURE_STATE_ENTER_PRIVATE_SCENE:
        case OH_SCREEN_CAPTURE_STATE_PAUSED_BY_USER:
        case OH_SCREEN_CAPTURE_STATE_PAUSED_BY_APP:
            transition(context, DD_VIDEO_ENDED, 0);
            break;
        default:
            break;
    }
}

static void captureError(OH_AVScreenCapture *capture, int32_t code, void *context)
{
    (void)capture;
    transition(context, DD_VIDEO_ENDED, code);
}

static void encoderError(OH_AVCodec *codec, int32_t code, void *context)
{
    (void)codec;
    transition(context, DD_VIDEO_ENDED, code);
}

static size_t annexBStartLength(const uint8_t *data, size_t size)
{
    if (size < 3 || data[0] != 0 || data[1] != 0) return 0;
    if (data[2] == 1) return 3;
    return size >= 4 && data[2] == 0 && data[3] == 1 ? 4 : 0;
}

// The codec can emit SPS/PPS before the system reports user approval.
// Keep only these parameter sets locally and discard all picture data.
static void rememberEarlyConfig(DDPhoneEncoder *encoder, const uint8_t *data, size_t size)
{
    if (size > EARLY_CONFIG_LIMIT - encoder->earlyConfigSize) return;
    for (size_t next = 0; next < size;) {
        const size_t start = annexBStartLength(data + next, size - next);
        if (start == 0 || size - next <= start + 1) return;
        next += start;
        const uint8_t nalType = data[next++] & 0x1f;
        if (nalType != 7 && nalType != 8) return;
        const size_t payload = next;
        while (next < size && annexBStartLength(data + next, size - next) == 0) ++next;
        if (next == payload) return;
    }
    if (!encoder->earlyConfig) {
        encoder->earlyConfig = malloc(EARLY_CONFIG_LIMIT);
        if (!encoder->earlyConfig) return;
    }
    memcpy(encoder->earlyConfig + encoder->earlyConfigSize, data, size);
    encoder->earlyConfigSize += size;
}

static void encodedFrame(OH_AVCodec *codec, uint32_t index, OH_AVBuffer *buffer, void *context)
{
    DDPhoneEncoder *encoder = context;
    OH_AVCodecBufferAttr attr;
    if (buffer && OH_AVBuffer_GetBufferAttr(buffer, &attr) == AV_ERR_OK && attr.size > 0 && attr.offset >= 0) {
        const uint8_t *base = OH_AVBuffer_GetAddr(buffer);
        const int32_t capacity = OH_AVBuffer_GetCapacity(buffer);
        if (base && capacity > 0 && attr.offset <= capacity && attr.size <= capacity - attr.offset) {
            const bool codecConfig = (attr.flags & AVCODEC_BUFFER_FLAGS_CODEC_DATA) != 0;
            const bool keyframe = (attr.flags & AVCODEC_BUFFER_FLAGS_SYNC_FRAME) != 0;
            const uint8_t *data = base + attr.offset;
            pthread_mutex_lock(&encoder->delivery);
            if (encoder->state == DD_VIDEO_ACTIVE) {
                encoder->onPacket(encoder->context, data, (size_t)attr.size, codecConfig, keyframe);
            } else if (encoder->state == DD_VIDEO_WAITING && codecConfig && !keyframe) {
                rememberEarlyConfig(encoder, data, (size_t)attr.size);
            }
            pthread_mutex_unlock(&encoder->delivery);
        }
    }
    OH_VideoEncoder_FreeOutputBuffer(codec, index);
}

static int prepareCodec(DDPhoneEncoder *encoder, int32_t width, int32_t height, int32_t fps, int64_t bitrate)
{
    encoder->codec = OH_VideoEncoder_CreateByMime(OH_AVCODEC_MIMETYPE_VIDEO_AVC);
    if (!encoder->codec) return AV_ERR_UNSUPPORT;
#ifdef DD_SHARE_INPUT_TRACE
    traceSurfaceInput(encoder);
#endif
    OH_AVFormat *format = OH_AVFormat_Create();
    if (!format) return AV_ERR_NO_MEMORY;
    const bool formatted = OH_AVFormat_SetIntValue(format, OH_MD_KEY_WIDTH, width) &&
        OH_AVFormat_SetIntValue(format, OH_MD_KEY_HEIGHT, height) &&
        OH_AVFormat_SetIntValue(format, OH_MD_KEY_PIXEL_FORMAT, AV_PIXEL_FORMAT_NV12) &&
        OH_AVFormat_SetDoubleValue(format, OH_MD_KEY_FRAME_RATE, fps) &&
        OH_AVFormat_SetLongValue(format, OH_MD_KEY_BITRATE, bitrate) &&
        OH_AVFormat_SetIntValue(format, OH_MD_KEY_I_FRAME_INTERVAL, 1000);
    int code = formatted ? OH_VideoEncoder_Configure(encoder->codec, format) : AV_ERR_INVALID_VAL;
    OH_AVFormat_Destroy(format);
    const OH_AVCodecCallback callbacks = { .onError = encoderError, .onNewOutputBuffer = encodedFrame };
    if (code == AV_ERR_OK) code = OH_VideoEncoder_RegisterCallback(encoder->codec, callbacks, encoder);
    if (code == AV_ERR_OK) code = OH_VideoEncoder_GetSurface(encoder->codec, &encoder->surface);
    if (code == AV_ERR_OK) code = OH_VideoEncoder_Prepare(encoder->codec);
    if (code == AV_ERR_OK) code = OH_VideoEncoder_Start(encoder->codec);
    encoder->encoding = code == AV_ERR_OK;
    return code;
}

static int startCapture(DDPhoneEncoder *encoder, int32_t width, int32_t height)
{
    encoder->capture = OH_AVScreenCapture_Create();
    if (!encoder->capture) return AV_SCREEN_CAPTURE_ERR_NO_MEMORY;
    OH_AVScreenCaptureConfig config = { .captureMode = OH_CAPTURE_HOME_SCREEN, .dataType = OH_ORIGINAL_STREAM };
    config.videoInfo.videoCapInfo.videoFrameWidth = width;
    config.videoInfo.videoCapInfo.videoFrameHeight = height;
    config.videoInfo.videoCapInfo.videoSource = OH_VIDEO_SOURCE_SURFACE_RGBA;
    int code = OH_AVScreenCapture_Init(encoder->capture, config);
    if (code == AV_SCREEN_CAPTURE_ERR_OK) code = OH_AVScreenCapture_SetStateCallback(encoder->capture, captureState, encoder);
    if (code == AV_SCREEN_CAPTURE_ERR_OK) code = OH_AVScreenCapture_SetErrorCallback(encoder->capture, captureError, encoder);
    if (code == AV_SCREEN_CAPTURE_ERR_OK) code = OH_AVScreenCapture_SetMicrophoneEnabled(encoder->capture, false);
    if (code == AV_SCREEN_CAPTURE_ERR_OK) {
        code = OH_AVScreenCapture_StartScreenCaptureWithSurface(encoder->capture, encoder->surface);
        encoder->submitted = code == AV_SCREEN_CAPTURE_ERR_OK;
    }
    return code;
}

DDPhoneEncoder *DDPhoneEncoderStart(int32_t width, int32_t height, int32_t fps, int64_t bitrate,
                                   DDPhoneVideoPacket onPacket, DDPhoneVideoStatus onStatus, void *context)
{
    if (!onPacket || !onStatus || width < 2 || width % 2 || height < 2 || height % 2 || fps <= 0 || bitrate <= 0) {
        return NULL;
    }
    DDPhoneEncoder *encoder = calloc(1, sizeof(*encoder));
    if (!encoder) return NULL;
    if (pthread_mutex_init(&encoder->delivery, NULL) != 0) {
        free(encoder);
        return NULL;
    }
    encoder->onPacket = onPacket;
    encoder->onStatus = onStatus;
    encoder->context = context;
    int code = prepareCodec(encoder, width, height, fps, bitrate);
    if (code == AV_ERR_OK) code = startCapture(encoder, width, height);
    if (code != 0) {
        transition(encoder, DD_VIDEO_ENDED, code);
        DDPhoneEncoderStop(encoder);
        return NULL;
    }
    return encoder;
}

void DDPhoneEncoderStop(DDPhoneEncoder *encoder)
{
    if (!encoder) return;
    transition(encoder, DD_VIDEO_ENDED, 0);
    if (encoder->capture) {
        if (encoder->submitted) OH_AVScreenCapture_StopScreenCapture(encoder->capture);
        OH_AVScreenCapture_Release(encoder->capture);
    }
    if (encoder->codec) {
        if (encoder->encoding) OH_VideoEncoder_Stop(encoder->codec);
        OH_VideoEncoder_Destroy(encoder->codec);
    }
    if (encoder->surface) OH_NativeWindow_DestroyNativeWindow(encoder->surface);
    pthread_mutex_destroy(&encoder->delivery);
    free(encoder);
}
