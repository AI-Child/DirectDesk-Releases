package main

import (
	"context"
	"errors"
	"time"

	"golang.org/x/sys/windows/registry"
)

const nativeIdentityRegistry = `SOFTWARE\DirectDesk\Identity`

// Set once by the Go linker when building a distribution for a particular service.
// Production code only reads these variables.
var compiledManagementURL string
var compiledIdentityURL string
var compiledPublishableKey string

type nativeEndpoints struct {
	management, identity, publishableKey string
}

func readMachineNativeEndpoints() (*nativeEndpoints, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, nativeIdentityRegistry, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if errors.Is(err, registry.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errNativeConfig
	}
	defer k.Close()
	management, mtype, e1 := k.GetStringValue("ManagementURL")
	identity, itype, e2 := k.GetStringValue("IdentityURL")
	if e1 != nil || e2 != nil || mtype != registry.SZ || itype != registry.SZ {
		return nil, errNativeConfig
	}
	key, keyType, keyErr := k.GetStringValue("PublishableKey")
	if keyErr != nil && !errors.Is(keyErr, registry.ErrNotExist) || keyErr == nil && (keyType != registry.SZ || !validPublishableKey(key)) {
		return nil, errNativeConfig
	}
	return &nativeEndpoints{management: management, identity: identity, publishableKey: key}, nil
}

func (e nativeEndpoints) bundledDeployment() (*nativeDeployment, error) {
	if e == (nativeEndpoints{}) {
		return nil, nil
	}
	return configuredNativeDeployment(e.management, e.identity, e.publishableKey)
}

func compiledNativeDeployment() (*nativeDeployment, error) {
	return (nativeEndpoints{compiledManagementURL, compiledIdentityURL, compiledPublishableKey}).bundledDeployment()
}

// Machine policy, when present, must supply a complete valid replacement.
// An unreadable policy never silently switches a user to a different service.
func selectNativeDeployment(machine *nativeEndpoints, machineErr error, bundled func() (*nativeDeployment, error)) (*nativeDeployment, error) {
	if machineErr != nil {
		return nil, errNativeConfig
	}
	if machine != nil {
		return configuredNativeDeployment(machine.management, machine.identity, machine.publishableKey)
	}
	return bundled()
}

func readNativeDeployment() (*nativeDeployment, error) {
	machine, err := readMachineNativeEndpoints()
	return selectNativeDeployment(machine, err, compiledNativeDeployment)
}

func nativeAccountError(err error) error {
	switch {
	case errors.Is(err, errNativeExpired):
		return errReauthRequired
	case errors.Is(err, errNativeUnavailable), errors.Is(err, context.DeadlineExceeded):
		return errTemporarilyUnavailable
	case errors.Is(err, context.Canceled):
		return errLoginCanceled
	default:
		return err
	}
}

func (d *nativeDeployment) login(ctx context.Context, username, password string) (sessionToken, error) {
	g, err := d.Login(ctx, username, password)
	if err != nil {
		return sessionToken{}, nativeAccountError(err)
	}
	return sessionToken{Access: g.Access, Expires: g.Expires, ReceivedAt: time.Now(), NativeDeployment: d.key(), NativeSession: g.Session, NativeSubject: g.Subject, NativeSessionID: g.SessionID}, nil
}

func (d *nativeDeployment) matches(t sessionToken) bool {
	return t.NativeDeployment == d.key() && nativeSecret(t.NativeSession) && nativeUUID(t.NativeSubject) &&
		(t.Owner == "" || t.Owner == t.NativeSubject) && t.Refresh == "" && !t.UseID && t.ID == "" &&
		((d.publishableKey == "" && t.NativeSessionID == "") || (d.publishableKey != "" && nativeUUID(t.NativeSessionID)))
}

func (d *nativeDeployment) renew(ctx context.Context, t sessionToken) (sessionToken, error) {
	if !d.matches(t) {
		return t, errReauthRequired
	}
	g, err := d.Refresh(ctx, t.NativeSession)
	if err != nil {
		return t, nativeAccountError(err)
	}
	if g.Subject != t.NativeSubject || g.SessionID != t.NativeSessionID {
		return t, errReauthRequired
	}
	t.Access, t.Expires, t.NativeSession = g.Access, g.Expires, g.Session
	t.ReceivedAt = time.Now()
	return t, nil
}

func (d *nativeDeployment) revoke(ctx context.Context, t sessionToken) error {
	if !d.matches(t) {
		return errReauthRequired
	}
	if d.publishableKey != "" {
		err := d.Logout(ctx, t.Access)
		if !errors.Is(err, errNativeExpired) {
			return nativeAccountError(err)
		}
		fresh, e := d.renew(ctx, t)
		if e != nil {
			return e
		}
		return nativeAccountError(d.Logout(ctx, fresh.Access))
	}
	return nativeAccountError(d.Logout(ctx, t.NativeSession))
}
