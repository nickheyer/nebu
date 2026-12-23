package runtimes

import (
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// What a runtime's own tool sizes for a launch, in bytes over its devices and host memory together
type Projected struct {
	// The cache of the model's layers
	Cache uint64
	// The buffers a compute pass works in
	Compute uint64
}

// A runtime whose installs carry a tool that sizes a launch's buffers from the model's header,
// loading no weights, so a plan holds what the runtime allocates instead of what a formula expects
type Projector interface {
	// The tool an install carries, empty when it carries none
	ProjectTool(in *v1.Install) string
	// The command that prints what a launch allocates, given what the tool's help lists, nil when
	// the launch asks for no projection or the tool cannot size it. The params are the ones the
	// command sizes where the tool takes no flag for the launch's own
	Project(in Launch, tool, help string) (*Command, estimate.Params, error)
	// Reads what the command printed
	Projected(output string) (Projected, error)
}
