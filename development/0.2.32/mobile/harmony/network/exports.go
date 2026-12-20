package main

/*
#include <stdint.h>
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"errors"
	"strings"
	"time"
	"unsafe"
)

// Each operation returns a new C string. Only a verified local endpoint or a
// fixed error code crosses the boundary; provider responses can contain secrets.
func reply(endpoint string, err error) *C.char {
	if err == nil {
		return C.CString(endpoint)
	}
	if strings.HasPrefix(err.Error(), "startup/") {
		return C.CString("!" + err.Error())
	}
	switch {
	case errors.Is(err, errAccount):
		return C.CString("!reauth")
	case errors.Is(err, errIdentity):
		return C.CString("!peer-identity")
	case errors.Is(err, errUnavailable), errors.Is(err, errAccess):
		return C.CString("!management-unavailable")
	case errors.Is(err, errRoute), errors.Is(err, context.DeadlineExceeded):
		return C.CString("!route-unavailable")
	default:
		return C.CString("!network-start")
	}
}

//export DirectDeskPhoneStart
func DirectDeskPhoneStart(dir, token *C.char, until C.int64_t) *C.char {
	if dir == nil || token == nil {
		return reply("", errAccess)
	}
	return reply(startPhone(C.GoString(dir), C.GoString(token), time.UnixMilli(int64(until))))
}

//export DirectDeskPhoneOpen
func DirectDeskPhoneOpen(peerID *C.char) *C.char {
	if peerID == nil {
		return reply("", errIdentity)
	}
	return reply(openPhoneDesktop(C.GoString(peerID)))
}

//export DirectDeskPhonePaths
func DirectDeskPhonePaths() *C.char { return C.CString(phonePaths()) }

//export DirectDeskPhoneStreamPath
func DirectDeskPhoneStreamPath(peerID *C.char, playerRTT C.int32_t) *C.char {
	if peerID == nil {
		return C.CString("{}")
	}
	return C.CString(phoneStreamPath(C.GoString(peerID), int(playerRTT)))
}

//export DirectDeskPhoneSendFile
func DirectDeskPhoneSendFile(peerID *C.char, fd C.int, name *C.char) *C.char {
	if peerID == nil || fd < 0 || name == nil {
		return C.CString("!未选中文件。")
	}
	if err := sendPhoneFile(C.GoString(peerID), int(fd), C.GoString(name)); err != nil {
		return C.CString("!" + err.Error())
	}
	return C.CString("")
}

//export DirectDeskPhoneFileStatus
func DirectDeskPhoneFileStatus(peerID *C.char) *C.char {
	if peerID == nil {
		return C.CString("")
	}
	return C.CString(phoneFileStatus(C.GoString(peerID)))
}

//export DirectDeskPhoneCancelFile
func DirectDeskPhoneCancelFile(peerID *C.char) {
	if peerID != nil {
		cancelPhoneFile(C.GoString(peerID))
	}
}

//export DirectDeskPhonePollFile
func DirectDeskPhonePollFile(peerID *C.char) *C.char {
	if peerID == nil {
		return C.CString("")
	}
	return C.CString(pollPhoneFile(C.GoString(peerID)))
}

//export DirectDeskPhoneReceiveFile
func DirectDeskPhoneReceiveFile(peerID, offerID *C.char) *C.char {
	if peerID == nil || offerID == nil {
		return C.CString("!接收请求已过期。")
	}
	path, err := receivePhoneFile(C.GoString(peerID), C.GoString(offerID))
	if err != nil {
		return C.CString("!" + err.Error())
	}
	return C.CString(path)
}

//export DirectDeskPhoneDeclineFile
func DirectDeskPhoneDeclineFile(peerID, offerID *C.char) {
	if peerID != nil && offerID != nil {
		declinePhoneFile(C.GoString(peerID), C.GoString(offerID))
	}
}

//export DirectDeskPhoneStop
func DirectDeskPhoneStop() { stopPhone() }

//export DirectDeskPhoneVideoPrepare
func DirectDeskPhoneVideoPrepare(peerID, invitation *C.char) C.uint64_t {
	if peerID == nil {
		return 0
	}
	return C.uint64_t(preparePhoneVideo(C.GoString(peerID), C.GoString(invitation)))
}

//export DirectDeskPhoneVideoInvitation
func DirectDeskPhoneVideoInvitation(peerID *C.char) *C.char {
	return C.CString(screenVideoInvitation(C.GoString(peerID)))
}

//export DirectDeskPhoneVideoApprove
func DirectDeskPhoneVideoApprove(id C.uint64_t) C.int {
	if share := lookupPhoneVideo(uint64(id)); share != nil && share.approve() {
		return 1
	}
	return 0
}

//export DirectDeskPhoneVideoEnableTouch
func DirectDeskPhoneVideoEnableTouch(id C.uint64_t) C.int {
	if share := lookupPhoneVideo(uint64(id)); share != nil && share.enableTouch() {
		return 1
	}
	return 0
}

//export DirectDeskPhoneVideoPollTouch
func DirectDeskPhoneVideoPollTouch(id C.uint64_t, out *C.uint16_t) C.int {
	share := lookupPhoneVideo(uint64(id))
	if out == nil || share == nil {
		return 0
	}
	gesture, ok := share.pollTouch()
	if !ok {
		return 0
	}
	values := unsafe.Slice(out, len(gesture))
	for i, value := range gesture {
		values[i] = C.uint16_t(value)
	}
	return 1
}

//export DirectDeskPhoneVideoFrame
func DirectDeskPhoneVideoFrame(id C.uint64_t, data *C.uint8_t, size C.size_t, config, keyframe C.int) C.int {
	if share := lookupPhoneVideo(uint64(id)); share != nil && data != nil && size <= phoneVideoMaxFrameBytes &&
		share.media.enqueue(unsafe.Slice((*byte)(unsafe.Pointer(data)), int(size)), config != 0, keyframe != 0) {
		return 1
	}
	return 0
}

//export DirectDeskPhoneVideoProgress
func DirectDeskPhoneVideoProgress(id C.uint64_t, pictures, written *C.uint32_t) C.int {
	if pictures == nil || written == nil {
		return 0
	}
	if share := lookupPhoneVideo(uint64(id)); share != nil {
		output, sent, waiting := share.media.progress()
		*pictures, *written = C.uint32_t(output), C.uint32_t(sent)
		if waiting {
			return 1
		}
	}
	return 0
}

//export DirectDeskPhoneVideoStop
func DirectDeskPhoneVideoStop(id C.uint64_t) {
	if share := lookupPhoneVideo(uint64(id)); share != nil {
		share.media.finish(phoneVideoStopped)
	}
}

//export DirectDeskPhoneVideoStatus
func DirectDeskPhoneVideoStatus(id C.uint64_t) C.uint32_t {
	if share := lookupPhoneVideo(uint64(id)); share != nil {
		return C.uint32_t(share.media.status())
	}
	return C.uint32_t(phoneVideoStopped)
}

//export DirectDeskPhoneFree
func DirectDeskPhoneFree(result *C.char) { C.free(unsafe.Pointer(result)) }

func main() {}
