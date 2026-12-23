package services

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/installs"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

func TestRuntimeServiceInspectInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx := context.Background()
	dir := t.TempDir()
	database, err := db.Open(filepath.Join(dir, "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	rts, err := runtimes.New(runtimes.All())
	if err != nil {
		t.Fatal(err)
	}

	serverBin := filepath.Join(dir, "llama-server")
	if err := os.WriteFile(serverBin, []byte("#!/bin/sh\necho \"version: 6400 (abc)\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := database.PutInstall(ctx, &v1.Install{
		Id:        "llama-rpc-1",
		RuntimeId: "llamacpp",
		Kind:      v1.InstallKind_INSTALL_KIND_BUILT,
		Path:      serverBin,
		Dir:       dir,
		Version:   "b6400",
		Facts:     map[string]string{"load_mode": "--load-mode"},
		CreatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	mgr := &installs.Manager{
		DB:       database,
		Runtimes: rts,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	svc := NewRuntimeService(rts, nil, mgr, nil)

	// Subprocess query returns stdout and exit_code.
	resp, err := svc.InspectInstall(ctx, connect.NewRequest(&v1.InspectInstallRequest{
		InstallId: "llama-rpc-1",
		Target:    "server",
		Query:     "version",
	}))
	if err != nil {
		t.Fatalf("InspectInstall version: %v", err)
	}
	if resp.Msg.GetExitCode() != 0 || !strings.Contains(resp.Msg.GetStdout(), "version: 6400") {
		t.Fatalf("unexpected InspectInstall response: %+v", resp.Msg)
	}

	// Disallowed query maps to CodeInvalidArgument.
	_, err = svc.InspectInstall(ctx, connect.NewRequest(&v1.InspectInstallRequest{
		InstallId: "llama-rpc-1",
		Target:    "server",
		Query:     "bogus",
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("disallowed query code = %v (err=%v), want InvalidArgument", connect.CodeOf(err), err)
	}

	// Unknown install maps to CodeNotFound.
	_, err = svc.InspectInstall(ctx, connect.NewRequest(&v1.InspectInstallRequest{
		InstallId: "does-not-exist",
		Target:    "server",
		Query:     "capabilities",
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown install code = %v (err=%v), want NotFound", connect.CodeOf(err), err)
	}
}
