//go:build (linux && !android) || (darwin && !ios)

package device

import (
	"reflect"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// fakeBus records each D-Bus call and answers it from replies, keyed by
// method.
type fakeBus struct {
	calls   []string
	args    map[string][]any
	replies map[string]func() ([]any, error)
}

func (b *fakeBus) call(_ string, path dbus.ObjectPath, method string, args ...any) ([]any, error) {
	b.calls = append(b.calls, string(path)+" "+method)
	if b.args == nil {
		b.args = map[string][]any{}
	}
	b.args[method] = args
	if r, ok := b.replies[method]; ok {
		return r()
	}
	return nil, nil
}

const (
	portalInhibit = "org.freedesktop.portal.Inhibit.Inhibit"
	portalClose   = "org.freedesktop.portal.Request.Close"
)

// fakePortal is a session bus whose portal answers Inhibit with reply, which
// may send the backend's Response code on resp.
type fakePortal struct {
	bus             fakeBus
	watched         dbus.ObjectPath
	stopped, closed int
}

func newFakePortal(reply func(watched dbus.ObjectPath, resp chan<- uint32) ([]any, error)) (*fakePortal, portalSession) {
	p := &fakePortal{}
	resp := make(chan uint32, 1)
	p.bus.replies = map[string]func() ([]any, error){
		portalInhibit: func() ([]any, error) { return reply(p.watched, resp) },
	}
	return p, portalSession{
		call:   p.bus.call,
		sender: ":1.42",
		watch: func(path dbus.ObjectPath) (<-chan uint32, func(), error) {
			p.watched = path
			return resp, func() { p.stopped++ }, nil
		},
		close: func() { p.closed++ },
	}
}

// TestIdleSleepLinuxPaths: the desktop portal's Suspend inhibitor, held once
// its backend answers 0 and released through Request.Close; with no portal, a
// refusal, or no answer within the wait, the hold fails.
func TestIdleSleepLinuxPaths(t *testing.T) {
	const wait = 20 * time.Millisecond

	t.Run("portal", func(t *testing.T) {
		// The backend answers after the reply, as a real portal's usually does.
		p, session := newFakePortal(func(watched dbus.ObjectPath, resp chan<- uint32) ([]any, error) {
			time.AfterFunc(5*time.Millisecond, func() { resp <- 0 })
			return []any{watched}, nil
		})
		release, err := inhibitIdleSleep(session, 2*time.Second)
		if err != nil {
			t.Fatalf("hold through the portal: %v", err)
		}
		args := p.bus.args[portalInhibit]
		var token string
		if len(args) == 3 {
			if opts, ok := args[2].(map[string]dbus.Variant); ok {
				token, _ = opts["handle_token"].Value().(string)
			}
		}
		want := []any{"", uint32(4), map[string]dbus.Variant{
			"reason": dbus.MakeVariant(inhibitReason), "handle_token": dbus.MakeVariant(token)}}
		if token == "" || !reflect.DeepEqual(args, want) {
			t.Fatalf("portal Inhibit args %v, want %v with a handle_token (Suspend only, so the screen still locks; the reason)", args, want)
		}
		if path := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/1_42/" + token); p.watched != path {
			t.Fatalf("watched %q for the Response, want %q, subscribed before the call", p.watched, path)
		}
		if p.stopped != 1 || p.closed != 0 {
			t.Fatalf("while held: watch stopped %d times, session closed %d; want 1, 0", p.stopped, p.closed)
		}
		release()
		if got := p.bus.calls[len(p.bus.calls)-1]; got != string(p.watched)+" "+portalClose || p.closed != 1 {
			t.Fatalf("release: last call %q, session closed %d; want Close on the request, closed once", got, p.closed)
		}
	})

	for name, reply := range map[string]func(dbus.ObjectPath, chan<- uint32) ([]any, error){
		"backend refuses": func(w dbus.ObjectPath, resp chan<- uint32) ([]any, error) { resp <- 2; return []any{w}, nil },
		"backend cancels": func(w dbus.ObjectPath, resp chan<- uint32) ([]any, error) { resp <- 1; return []any{w}, nil },
		"no answer":       func(w dbus.ObjectPath, _ chan<- uint32) ([]any, error) { return []any{w}, nil },
		"another request": func(_ dbus.ObjectPath, resp chan<- uint32) ([]any, error) {
			resp <- 0
			return []any{dbus.ObjectPath("/org/freedesktop/portal/desktop/request/1_42/other")}, nil
		},
		"no portal service": func(dbus.ObjectPath, chan<- uint32) ([]any, error) {
			return nil, dbus.Error{Name: "org.freedesktop.DBus.Error.ServiceUnknown"}
		},
		"no Inhibit backend": func(dbus.ObjectPath, chan<- uint32) ([]any, error) {
			return nil, dbus.Error{Name: "org.freedesktop.DBus.Error.UnknownMethod"}
		},
		"portal refuses": func(dbus.ObjectPath, chan<- uint32) ([]any, error) {
			return nil, dbus.Error{Name: "org.freedesktop.DBus.Error.AccessDenied"}
		},
		"no request handle": func(dbus.ObjectPath, chan<- uint32) ([]any, error) { return nil, nil },
	} {
		t.Run(name, func(t *testing.T) {
			p, session := newFakePortal(reply)
			if _, err := inhibitIdleSleep(session, wait); err == nil {
				t.Fatalf("held with %s", name)
			}
			if p.stopped != 1 || p.closed != 1 {
				t.Fatalf("after the failure: watch stopped %d times, session closed %d; want 1, 1", p.stopped, p.closed)
			}
		})
	}
}
