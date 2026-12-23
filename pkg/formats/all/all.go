// Package all lists every format nebu reads.
package all

import (
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/formats/diffusers"
	"github.com/lotekrelay/nebu/pkg/formats/diffusion"
	"github.com/lotekrelay/nebu/pkg/formats/gguf"
	"github.com/lotekrelay/nebu/pkg/formats/nemo"
	"github.com/lotekrelay/nebu/pkg/formats/onnx"
	"github.com/lotekrelay/nebu/pkg/formats/peft"
	"github.com/lotekrelay/nebu/pkg/formats/relay"
	"github.com/lotekrelay/nebu/pkg/formats/safetensors"
)

// Every format, the registry ordering them by priority
func Formats() []formats.Format {
	return append([]formats.Format{gguf.Format{}, diffusers.Format{}, peft.Format{}, safetensors.Format{}, nemo.Packed{}, nemo.Directory{}, diffusion.Format{}, onnx.Format{}}, relay.Formats()...)
}

// The registry over every format
func Registry() (*formats.Registry, error) {
	return formats.New(Formats())
}
