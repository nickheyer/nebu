// Package services implements the Connect service handlers.
package services

import (
	"context"
	"errors"
	"io/fs"
	"net/http"

	"connectrpc.com/connect"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/bots"
	"github.com/lotekrelay/nebu/internal/chats"
	"github.com/lotekrelay/nebu/internal/custom"
	"github.com/lotekrelay/nebu/internal/formations"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/mesh"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/internal/settings"
	"github.com/lotekrelay/nebu/internal/slots"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/internal/tools"
	"github.com/lotekrelay/nebu/internal/voices"
	"github.com/lotekrelay/nebu/pkg/build"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/store"
	"github.com/lotekrelay/nebu/pkg/transfer"
)

// Maps domain errors onto Connect codes
func wrap(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	case errors.Is(err, sources.ErrUnknownSource), errors.Is(err, runtimes.ErrUnknownRuntime), errors.Is(err, formats.ErrUnknownGroup),
		errors.Is(err, tasks.ErrUnknownTask), errors.Is(err, store.ErrNotStored),
		errors.Is(err, installs.ErrUnknownInstall), errors.Is(err, instances.ErrUnknownInstance),
		errors.Is(err, installs.ErrUnknownBuild), errors.Is(err, build.ErrUnknownRecipe),
		errors.Is(err, slots.ErrUnknownSlot), errors.Is(err, bots.ErrUnknownBot), errors.Is(err, auth.ErrUnknownUser), errors.Is(err, auth.ErrUnknownToken), errors.Is(err, auth.ErrUnknownCredential),
		errors.Is(err, chats.ErrUnknownConversation), errors.Is(err, voices.ErrUnknownVoice), errors.Is(err, mesh.ErrUnknownNode), errors.Is(err, formations.ErrUnknownFormation),
		errors.Is(err, pools.ErrNotFound), errors.Is(err, tools.ErrUnknownServer), errors.Is(err, custom.ErrUnknownCustomRuntime):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, pools.ErrConflict):
		return connect.NewError(connect.CodeAlreadyExists, err)
	case errors.Is(err, pools.ErrManaged), errors.Is(err, pools.ErrInUse), errors.Is(err, installs.ErrInUse), errors.Is(err, custom.ErrInUse):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, pools.ErrInvalid), errors.Is(err, custom.ErrInvalid), errors.Is(err, custom.ErrFileTooLarge):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, custom.ErrReadOnly), errors.Is(err, custom.ErrPathEscape):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, bots.ErrNotRunning), errors.Is(err, auth.ErrLastUser), errors.Is(err, mesh.ErrNoMesh), errors.Is(err, sources.ErrNoCredential):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, mesh.ErrMesh), errors.Is(err, formations.ErrFormation):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, runtimes.ErrParam), errors.Is(err, build.ErrSelection), errors.Is(err, slots.ErrSlot), errors.Is(err, sources.ErrSource),
		errors.Is(err, settings.ErrSetting), errors.Is(err, tools.ErrServer), errors.Is(err, bots.ErrBot), errors.Is(err, auth.ErrUser), errors.Is(err, auth.ErrToken), errors.Is(err, auth.ErrProviderCredential), errors.Is(err, chats.ErrChat), errors.Is(err, voices.ErrVoice), errors.Is(err, host.ErrInvalidField):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, voices.ErrUnavailable):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, auth.ErrCredentials):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, fs.ErrNotExist):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, fs.ErrPermission):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, transfer.ErrDigestMismatch):
		return connect.NewError(connect.CodeDataLoss, err)
	case errors.Is(err, store.ErrNoRoom):
		return connect.NewError(connect.CodeResourceExhausted, err)
	case errors.Is(err, sources.ErrUnsupported):
		return connect.NewError(connect.CodeUnimplemented, err)
	case sources.IsStatus(err, http.StatusNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case sources.IsStatus(err, http.StatusUnauthorized), sources.IsStatus(err, http.StatusForbidden):
		return connect.NewError(connect.CodePermissionDenied, err)
	case sources.IsStatus(err, http.StatusTooManyRequests):
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

// Answers with the message, or the error mapped onto its code
func reply[R any](msg *R, err error) (*connect.Response[R], error) {
	if err != nil {
		return nil, wrap(err)
	}
	return connect.NewResponse(msg), nil
}
