package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errDeviceReauthRequired = fmt.Errorf("%w 内置网络拒绝续延本机设备授权。", errReauthRequired)

const (
	deviceAuthLead   = 5 * time.Minute
	deviceAuthRetry  = 30 * time.Second
	deviceAuthWindow = 20 * time.Second
)

type deviceAuthClient interface {
	DeviceAuthDeadline() time.Time
	ExtendDeviceAuth(context.Context, string) error
}

// Account token renewal and the tunnel's device session are separate. Ask
// the server to extend the latter only with an already verified account grant.
type deviceSessionRenewal struct {
	nextAttempt time.Time
	result      <-chan error
	cancel      context.CancelFunc
}

func (r *deviceSessionRenewal) start(ctx context.Context, client deviceAuthClient, previous sessionToken, now time.Time, fresh func() (sessionToken, error)) error {
	deadline := client.DeviceAuthDeadline()
	if r.result != nil || ctx.Err() != nil || deadline.IsZero() || !now.Before(deadline) || deadline.Sub(now) > deviceAuthLead ||
		now.Before(r.nextAttempt) || (previous.Refresh == "" && previous.NativeSession == "") {
		return nil
	}
	r.nextAttempt = now.Add(deviceAuthRetry)
	token, err := fresh()
	if err != nil {
		return err
	}
	// Management claims JWTs once, including during registration. Use only a
	// newly issued grant verified for this device's existing account.
	jwt := token.registrationToken()
	if ctx.Err() != nil || jwt == previous.registrationToken() || !validCredential(jwt) || !time.Now().Add(deviceAuthWindow).Before(token.Expires) {
		return nil
	}
	request, cancel := context.WithTimeout(ctx, deviceAuthWindow)
	result := make(chan error, 1)
	r.result, r.cancel = result, cancel
	go func() {
		defer cancel()
		result <- client.ExtendDeviceAuth(request, jwt)
	}()
	return nil
}

func (r *deviceSessionRenewal) complete(err error) error {
	r.cancel()
	r.result, r.cancel = nil, nil
	var reply interface{ GRPCStatus() *status.Status }
	if errors.As(err, &reply) && status.Code(err) == codes.Unauthenticated && reply.GRPCStatus().Message() == "JWT already used" {
		// A prior attempt may have completed before a reply was lost. Request
		// a fresh verified credential on the next scheduled attempt.
		return nil
	}
	switch status.Code(err) {
	case codes.PermissionDenied, codes.Unauthenticated, codes.NotFound:
		return errDeviceReauthRequired
	default:
		// A temporarily unavailable or older server leaves the previous
		// deadline in force. The client must not invent a new one.
		return nil
	}
}

func (r *deviceSessionRenewal) stop() {
	if r.cancel != nil {
		r.cancel()
	}
	*r = deviceSessionRenewal{}
}
