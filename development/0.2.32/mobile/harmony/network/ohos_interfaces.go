package main

/*
#cgo LDFLAGS: -lnet_connection
#include <stdlib.h>
#include <net/if.h>
#include <network/netmanager/net_connection.h>
*/
import "C"

import (
	"errors"
	"net"
	"unsafe"

	ddnet "github.com/netbirdio/netbird/client/internal/stdnet"
	"github.com/pion/transport/v3"
)

// ICE asks again when the default connection changes. Read the current network
// through the Harmony application API, using the app's GET_NETWORK_INFO grant.
func init() { ddnet.PlatformInterfaces = harmonyInterfaces }

func harmonyInterfaces() ([]*transport.Interface, error) {
	var handle C.NetConn_NetHandle
	if C.OH_NetConn_GetDefaultNet(&handle) != 0 {
		return nil, errors.New("default network unavailable")
	}
	props := (*C.NetConn_ConnectionProperties)(C.calloc(1, C.sizeof_NetConn_ConnectionProperties))
	if props == nil {
		return nil, errors.New("network properties allocation failed")
	}
	defer C.free(unsafe.Pointer(props))
	if C.OH_NetConn_GetConnectionProperties(&handle, props) != 0 {
		return nil, errors.New("network properties unavailable")
	}
	name := C.GoString(&props.ifaceName[0])
	if name == "" || props.netAddrListSize < 1 || int(props.netAddrListSize) > len(props.netAddrList) {
		return nil, errors.New("network interface has no addresses")
	}
	nic := transport.NewInterface(net.Interface{Name: name, Index: int(C.if_nametoindex(&props.ifaceName[0])), MTU: int(props.mtu), Flags: net.FlagUp})
	count := 0
	for i := 0; i < int(props.netAddrListSize); i++ {
		a := &props.netAddrList[i]
		ip := net.ParseIP(C.GoString(&a.address[0]))
		if ip == nil || ip.IsUnspecified() || ip.IsLoopback() {
			continue
		}
		bits := 128
		if v4 := ip.To4(); v4 != nil {
			ip = v4
			bits = 32
		}
		mask := net.CIDRMask(int(a.prefixlen), bits)
		if mask == nil {
			continue
		}
		nic.AddAddress(&net.IPNet{IP: ip, Mask: mask})
		count++
	}
	if count == 0 {
		return nil, errors.New("network interface has no usable address")
	}
	return []*transport.Interface{nic}, nil
}
