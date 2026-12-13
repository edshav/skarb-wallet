//go:build linux && !android

package device

import (
	"bufio"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/godbus/dbus/v5"
)

// TestIdleSleepNoPortal: with no session bus, and so no portal, the hold
// fails and the banner's flag is set, rather than any other inhibitor held.
func TestIdleSleepNoPortal(t *testing.T) {
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "disabled:")
	s := idleSleep{hold: holdIdleSleep}
	s.step(true)
	if s.release != nil || !s.Failed() {
		if s.release != nil {
			s.release()
		}
		t.Fatalf("no session bus: held %v, failed %v; want false, true", s.release != nil, s.Failed())
	}
}

// fakeInhibit is a portal on a real bus: Inhibit sends the backend's code as
// the request's Response before it replies, the earliest a portal can.
type fakeInhibit struct {
	conn  *dbus.Conn
	code  uint32
	flags uint32
}

func (p *fakeInhibit) Inhibit(sender dbus.Sender, _ string, flags uint32, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	p.flags = flags
	token, _ := opts["handle_token"].Value().(string)
	path := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" +
		strings.ReplaceAll(strings.TrimPrefix(string(sender), ":"), ".", "_") + "/" + token)
	if err := p.conn.Emit(path, "org.freedesktop.portal.Request.Response", p.code, map[string]dbus.Variant{}); err != nil {
		return "", dbus.MakeFailedError(err)
	}
	return path, nil
}

// TestIdleSleepPortalBus: the real hold on a private session bus against a
// fake portal: held when its backend answers 0, a failure when it answers 2.
func TestIdleSleepPortalBus(t *testing.T) {
	daemon, err := exec.LookPath("dbus-daemon")
	if err != nil {
		if os.Getenv("CI") == "true" {
			t.Fatalf("dbus-daemon: %v", err)
		}
		t.Skipf("dbus-daemon: %v", err)
	}
	cmd := exec.Command(daemon, "--session", "--nofork", "--print-address")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start dbus-daemon: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("dbus-daemon address: %v", err)
	}
	addr = strings.TrimSpace(addr)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", addr)

	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatalf("portal's connection: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	portal := &fakeInhibit{conn: conn}
	if err := conn.Export(portal, "/org/freedesktop/portal/desktop", "org.freedesktop.portal.Inhibit"); err != nil {
		t.Fatal(err)
	}
	if reply, err := conn.RequestName("org.freedesktop.portal.Desktop", dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("own the portal's name: %v, %v", reply, err)
	}

	release, err := holdIdleSleep()
	if err != nil {
		t.Fatalf("backend answered 0: %v", err)
	}
	release()
	if portal.flags != 4 {
		t.Fatalf("flags %d, want 4", portal.flags)
	}
	portal.code = 2
	if release, err := holdIdleSleep(); err == nil {
		release()
		t.Fatal("held with the backend answering 2")
	}
}
