#ifndef DIRECTDESK_PHONE_PICTURE_PROGRESS_H
#define DIRECTDESK_PHONE_PICTURE_PROGRESS_H

#include <stdbool.h>
#include <stdint.h>

typedef struct {
    bool pending;
    uint64_t requestedAt;
    uint32_t picturesAtRequest;
} DDFrameProgress;

// Poll only from the share monitor. A reconnect can complete between two
// polls, so use the actual missing-reference state, not a socket transition.
static inline bool DDNeedSync(DDFrameProgress *progress, bool missing, uint32_t pictures, uint64_t nowMs)
{
    if (!missing) {
        progress->pending = false;
        return false;
    }
    // A static or sleeping surface cannot be made live by repeatedly asking
    // for a keyframe. Retry only when the encoder is producing new pictures.
    if (progress->pending && (pictures == progress->picturesAtRequest ||
                              nowMs - progress->requestedAt < 1000)) return false;
    progress->pending = true;
    progress->requestedAt = nowMs;
    progress->picturesAtRequest = pictures;
    return true;
}

#endif
