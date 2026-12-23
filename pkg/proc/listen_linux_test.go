//go:build linux

package proc

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func init() {
	helpers["nondumpable"] = func() {
		if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
			fmt.Println("error", err)
			return
		}
		fmt.Println("ready")
		time.Sleep(time.Minute)
	}
}

// A non-dumpable descendant whose /proc/<pid>/fd denies access is skipped so the rest of the tree succeeds
func TestListeningPortsSkipsUnreadableDescendant(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses /proc/<pid>/fd permission checks")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	want := ln.Addr().(*net.TCPAddr).Port

	cmd := helper("nondumpable")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tree := Adopt(cmd)
	defer func() {
		tree.Kill()
		cmd.Wait()
		tree.Close()
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if line != "ready\n" {
		t.Fatalf("helper said %q", line)
	}
	if _, err := os.ReadDir("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/fd"); !errors.Is(err, os.ErrPermission) {
		t.Skipf("environment allows reading non-dumpable child fd dir (err=%v)", err)
	}

	ports, err := ListeningPorts(os.Getpid())
	if err != nil {
		t.Fatalf("ListeningPorts(self) with unreadable descendant failed: %v", err)
	}
	if !slices.Contains(ports, want) {
		t.Fatalf("ListeningPorts(self) = %v, want port %d", ports, want)
	}
	if _, err := ListeningPorts(cmd.Process.Pid); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("ListeningPorts(unreadable root) err = %v, want permission error", err)
	}
}
