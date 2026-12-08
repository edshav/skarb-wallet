//go:build (linux && !android) || (darwin && !ios)

// Linux's inhibitor, built on macOS too only so that its tests run there;
// macOS itself takes the power assertion in idlesleep_darwin.go.

package device

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
)

// dbusCall makes one D-Bus method call and returns its reply's body.
type dbusCall func(dest string, path dbus.ObjectPath, method string, args ...any) ([]any, error)

func busCall(conn *dbus.Conn) dbusCall {
	return func(dest string, path dbus.ObjectPath, method string, args ...any) ([]any, error) {
		c := conn.Object(dest, path).Call(method, 0, args...)
		return c.Body, c.Err
	}
}

// portalSession is the session bus as the portal's inhibitor uses it.
type portalSession struct {
	call   dbusCall
	sender string // the connection's unique name, such as ":1.42"
	// watch delivers the Response codes of the request at path until stop.
	watch func(path dbus.ObjectPath) (responses <-chan uint32, stop func(), err error)
	close func()
}

// inhibitIdleSleep takes the desktop portal's Suspend inhibitor, which GNOME
// and KDE honour for their idle suspend while the screen still dims and locks
// (Idle would keep it unlocked for the whole swap). It is held once the
// backend answers 0. No portal, a refusal, or no answer within wait is a
// failure: the banner then asks the user to turn sleep off.
func inhibitIdleSleep(s portalSession, wait time.Duration) (func(), error) {
	const portal, desktop = "org.freedesktop.portal.Desktop", dbus.ObjectPath("/org/freedesktop/portal/desktop")
	// The request's path follows from the token, so the subscription is in
	// place before the portal can answer.
	token := fmt.Sprintf("skarb%d", requestTokens.Add(1))
	path := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" +
		strings.ReplaceAll(strings.TrimPrefix(s.sender, ":"), ".", "_") + "/" + token)
	responses, stop, err := s.watch(path)
	if err != nil {
		s.close()
		return nil, fmt.Errorf("portal Inhibit: watch the request: %w", err)
	}
	err = func() error {
		body, err := s.call(portal, desktop, "org.freedesktop.portal.Inhibit.Inhibit", "", uint32(4),
			map[string]dbus.Variant{"reason": dbus.MakeVariant(inhibitReason), "handle_token": dbus.MakeVariant(token)})
		if err != nil {
			return err
		}
		if handle, ok := firstArg[dbus.ObjectPath](body); !ok || handle != path {
			return fmt.Errorf("reply %v is not the request %s", body, path)
		}
		// The portal returns the handle at once and asks its backend after;
		// the backend's answer is the request's Response.
		select {
		case code := <-responses:
			if code != 0 {
				return fmt.Errorf("the backend answered %d", code)
			}
			return nil
		case <-time.After(wait):
			return fmt.Errorf("no answer from the backend within %v", wait)
		}
	}()
	stop()
	if err != nil {
		s.close() // closing the connection also ends a request granted later
		return nil, fmt.Errorf("portal Inhibit: %w", err)
	}
	return func() {
		s.call(portal, path, "org.freedesktop.portal.Request.Close")
		s.close()
	}, nil
}

// requestTokens numbers the portal requests' handle tokens.
var requestTokens atomic.Uint32

func firstArg[T any](body []any) (T, bool) {
	var v T
	if len(body) == 0 {
		return v, false
	}
	v, ok := body[0].(T)
	return v, ok
}
