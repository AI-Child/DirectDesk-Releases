#ifndef DIRECTDESK_HARMONY_SCREEN_ENCODER_H
#define DIRECTDESK_HARMONY_SCREEN_ENCODER_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

typedef struct DDPhoneEncoder DDPhoneEncoder;

typedef enum { DD_VIDEO_WAITING, DD_VIDEO_ACTIVE, DD_VIDEO_ENDED } DDPhoneVideoState;

typedef void (*DDPhoneVideoPacket)(void *context, const uint8_t *bytes, size_t size, bool codecConfig, bool keyframe);
typedef void (*DDPhoneVideoStatus)(void *context, DDPhoneVideoState state, int32_t error);

// Start from an explicit local share action. This uses the system consent
// prompt; until it succeeds, no captured video is delivered to onPacket.
// Callbacks must return promptly and must not start or destroy the encoder.
// Packet bytes are valid only until the callback returns.
DDPhoneEncoder *DDPhoneEncoderStart(int32_t width, int32_t height, int32_t fps, int64_t bitrate,
                                   DDPhoneVideoPacket onPacket, DDPhoneVideoStatus onStatus,
                                   void *context);
void DDPhoneEncoderStop(DDPhoneEncoder *encoder);

#endif
