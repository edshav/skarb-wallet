//go:build linux && !android

package device

import (
	"fmt"
	"time"

	"github.com/godbus/dbus/v5"
)

// portalWait bounds the wait for the portal backend's answer; a hold that
// times out is tried again at the next check.
const portalWait = 5 * time.Second

// holdIdleSleep takes the desktop portal's inhibitor (inhibitIdleSleep); with
// no session bus there is no portal, so it fails.
func holdIdleSleep() (func(), error) {
	conn, err := sessionBus()
	if err != nil {
		return nil, fmt.Errorf("session bus: %w", err)
	}
	return inhibitIdleSleep(portalSession{
		call:   busCall(conn),
		sender: conn.Names()[0],
		watch:  watchResponse(conn),
		close:  func() { conn.Close() },
	}, portalWait)
}

// watchResponse subscribes to a portal request's Response signal.
func watchResponse(conn *dbus.Conn) func(dbus.ObjectPath) (<-chan uint32, func(), error) {
	return func(path dbus.ObjectPath) (<-chan uint32, func(), error) {
		match := []dbus.MatchOption{dbus.WithMatchObjectPath(path),
			dbus.WithMatchInterface("org.freedesktop.portal.Request"), dbus.WithMatchMember("Response")}
		if err := conn.AddMatchSignal(match...); err != nil {
			return nil, nil, err
		}
		signals := make(chan *dbus.Signal, 8)
		conn.Signal(signals)
		responses, done := make(chan uint32, 1), make(chan struct{})
		go func() {
			for {
				select {
				case sig, ok := <-signals:
					if !ok {
						return
					}
					if sig.Path != path || sig.Name != "org.freedesktop.portal.Request.Response" {
						continue
					}
					if code, ok := firstArg[uint32](sig.Body); ok {
						select {
						case responses <- code:
						default:
						}
					}
				case <-done:
					return
				}
			}
		}()
		return responses, func() {
			close(done)
			conn.RemoveSignal(signals)
			conn.RemoveMatchSignal(match...)
		}, nil
	}
}

// sessionBus connects to the user's session bus without starting one:
// dbus.ConnectSessionBus would run dbus-launch, and a portal on a bus no
// desktop listens to would inhibit nothing.
func sessionBus() (*dbus.Conn, error) {
	conn, err := dbus.SessionBusPrivateNoAutoStartup()
	if err != nil {
		return nil, err
	}
	if err = conn.Auth(nil); err == nil {
		err = conn.Hello()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}
