package main

import (
	"context"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	deviceAuthLead   = 5 * time.Minute
	deviceAuthWindow = 20 * time.Second
)

type deviceAuthClient interface {
	DeviceAuthDeadline() time.Time
	ExtendDeviceAuth(context.Context, string) error
}

// The server consumes a registration JWT once. A lost reply followed by a
// duplicate must not sign out a device. Neither a duplicate nor a transient
// failure changes the actual deadline maintained by the management engine.
func deviceAuthRejected(err error) bool {
	var reply interface{ GRPCStatus() *status.Status }
	if errors.As(err, &reply) && status.Code(err) == codes.Unauthenticated && reply.GRPCStatus().Message() == "JWT already used" {
		return false
	}
	switch status.Code(err) {
	case codes.PermissionDenied, codes.Unauthenticated, codes.NotFound:
		return true
	}
	return false
}
