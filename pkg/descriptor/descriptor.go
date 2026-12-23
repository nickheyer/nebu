// Package descriptor builds format neutral model descriptors from headers.
package descriptor

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/lotekrelay/nebu/pkg/archs"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/formats/diffusion"
	"github.com/lotekrelay/nebu/pkg/precision"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/speech"
	"github.com/lotekrelay/nebu/pkg/text"
)

// Metadata key naming the builder revision that made a descriptor
const RevisionKey = "nebu.descriptor_revision"

// Revision is the current descriptor builder revision.
const Revision = "8"

// Whether the current builder revision made the descriptor
func Current(d *v1.Descriptor) bool { return d.GetMetadata()[RevisionKey] == Revision }

// Builds descriptors using format readers, attention families, and precision tables.
type Builder struct {
	Formats *formats.Registry
	Archs   *archs.Registry
	Scale   precision.Scale
	// Kinds of a file by its header, for architectures a runtime names as its own.
	ArchKinds map[string]func(header map[string]string) []v1.ModelKind
}

// Returns the attention family used to size the descriptor.
func (b *Builder) Family(d *v1.Descriptor) archs.Arch {
	return b.Archs.Get(d.GetFamily())
}

func (b *Builder) Build(raw *v1.RawModel) (*v1.Descriptor, error) {
	f := b.Formats.Get(raw.GetFormatId())
	if f == nil {
		return nil, fmt.Errorf("unknown format %q", raw.GetFormatId())
	}
	d := &v1.Descriptor{
		FormatId:     raw.GetFormatId(),
		Group:        raw.GetGroup(),
		Architecture: f.Architecture(raw),
		Metadata:     f.Metadata(raw),
	}
	params := f.Params(raw)
	groups := map[string]*v1.TensorGroup{}
	maxLayer := int32(-1)
	draftFrom := f.DraftFrom(params)
	for _, t := range raw.GetTensors() {
		kind, layer := f.Tensor(t.GetName())
		// Layers beyond the main stack are prediction heads.
		if draftFrom >= 0 && layer >= draftFrom && (kind == v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER || kind == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS) {
			kind = v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT
		}
		id := text.Enum(kind)
		if layer >= 0 {
			id += "." + strconv.Itoa(int(layer))
			if kind != v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT {
				maxLayer = max(maxLayer, layer)
			}
		}
		g, ok := groups[id]
		if !ok {
			g = &v1.TensorGroup{Id: id, Kind: kind, Layer: layer}
			groups[id] = g
		}
		elements := f.Elements(t, raw)
		g.Bytes += t.GetBytes()
		g.Elements += elements
		d.TotalBytes += t.GetBytes()
		d.ParameterCount += elements
	}
	for _, g := range groups {
		d.Groups = append(d.Groups, g)
	}
	sort.Slice(d.Groups, func(i, j int) bool {
		if d.Groups[i].GetKind() != d.Groups[j].GetKind() {
			return d.Groups[i].GetKind() < d.Groups[j].GetKind()
		}
		return d.Groups[i].GetLayer() < d.Groups[j].GetLayer()
	})
	if d.ParameterCount > 0 {
		d.BitsPerWeight = float64(d.TotalBytes) * 8 / float64(d.ParameterCount)
	}
	params.Derive(float64(maxLayer + 1))
	d.Params = params.Map()
	d.ExpertLayers = expertLayersOf(d.Groups, params, draftFrom)
	if family := b.Archs.Pick(d.Architecture, params); family != nil {
		d.Family = family.ID()
	}
	d.Precision = b.precision(f.Precision(raw, d.GetGroup()), d.GetBitsPerWeight())
	WithKinds(d, b.kindsOf(d, raw.GetMetadata()))
	if d.Kind == v1.ModelKind_MODEL_KIND_DIFFUSION {
		d.Generates = diffusion.Generates(diffusion.FamilyOf(d))
	}
	if d.Metadata == nil {
		d.Metadata = map[string]string{}
	}
	d.Metadata[RevisionKey] = Revision
	return d, nil
}

// Classifies denoisers, standalone components, speech models, transcription models, and language models. A
// checkpoint whose config says it answers in audio is a speech model, and one whose config says it only listens is a
// transcription model. A file whose architecture a runtime names as its own is what that runtime reads of its header,
// which may be more than one kind.
func (b *Builder) kindsOf(d *v1.Descriptor, header map[string]string) []v1.ModelKind {
	switch meta := d.GetMetadata(); {
	case meta[speech.KeyCodec] != "":
		return []v1.ModelKind{v1.ModelKind_MODEL_KIND_COMPONENT}
	case speech.FamilyOf(meta) != "":
		return []v1.ModelKind{v1.ModelKind_MODEL_KIND_SPEECH}
	case meta[speech.KeyHears] != "":
		return []v1.ModelKind{v1.ModelKind_MODEL_KIND_TRANSCRIPTION}
	}
	if kinds, ok := b.ArchKinds[d.GetArchitecture()]; ok {
		if got := kinds(header); len(got) > 0 {
			return got
		}
	}
	return []v1.ModelKind{b.kindOf(d)}
}

// Classifies what says nothing of audio by its tensors. Language models used as text encoders retain their language kind.
func (b *Builder) kindOf(d *v1.Descriptor) v1.ModelKind {
	var denoiser, part, language bool
	for _, g := range d.GetGroups() {
		switch g.GetKind() {
		case v1.TensorGroupKind_TENSOR_GROUP_KIND_DIFFUSION:
			denoiser = true
		case v1.TensorGroupKind_TENSOR_GROUP_KIND_VAE, v1.TensorGroupKind_TENSOR_GROUP_KIND_TEXT_ENCODER:
			part = true
		case v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS:
			language = true
		}
	}
	profile := diffusion.ProfileOf(d)
	switch {
	case denoiser || profile.Family != "" && !language:
		return v1.ModelKind_MODEL_KIND_DIFFUSION
	case profile.Component != "" && profile.Component != "llm":
		return v1.ModelKind_MODEL_KIND_COMPONENT
	case diffusion.Component(d.GetArchitecture()) && diffusion.Canonical(d.GetArchitecture()) != "llm":
		return v1.ModelKind_MODEL_KIND_COMPONENT
	case d.GetFormatId() == "diffusion":
		// Non-denoiser checkpoints in this format are components.
		return v1.ModelKind_MODEL_KIND_COMPONENT
	case part && !language:
		return v1.ModelKind_MODEL_KIND_COMPONENT
	}
	return v1.ModelKind_MODEL_KIND_LANGUAGE
}

// Resolves precision labels from format metadata and the level table.
func (b *Builder) precision(w formats.Words, measured float64) *v1.Precision {
	bits := w.Bits
	if bits == 0 && measured > 0 {
		// Round widths above 8 bits and floor quantized widths such as 4.6.
		if measured >= 12 {
			bits = uint32(math.Round(measured))
		} else {
			bits = uint32(math.Floor(measured))
		}
	}
	level := b.Scale.Level(bits)
	out := &v1.Precision{Bits: bits, Label: level.Label, Blurb: level.Blurb, Level: level.Quality}
	if len(w.Labels) > 0 && out.Level > 0 {
		out.Label += " " + strings.Join(w.Labels, ", ")
	}
	if len(w.Notes) > 0 {
		note := strings.Join(w.Notes, ", ")
		out.Blurb = strings.TrimSpace(out.Blurb + " " + strings.ToUpper(note[:1]) + note[1:] + ".")
	}
	return out
}

// expertLayersOf returns sorted unique expert-bearing layer indices from indexed expert groups,
// falling back to header metadata when expert groups are unindexed or absent.
func expertLayersOf(groups []*v1.TensorGroup, p formats.Params, draftFrom int32) []int32 {
	seen := map[int32]bool{}
	var indexed []int32
	for _, g := range groups {
		if g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS && g.GetLayer() >= 0 {
			if !seen[g.GetLayer()] {
				seen[g.GetLayer()] = true
				indexed = append(indexed, g.GetLayer())
			}
		}
	}
	if len(indexed) > 0 {
		sort.Slice(indexed, func(i, j int) bool { return indexed[i] < indexed[j] })
		return indexed
	}
	return expertLayersFromMeta(p, draftFrom)
}

func expertLayersFromMeta(p formats.Params, draftFrom int32) []int32 {
	n := int(p.Layers)
	if draftFrom >= 0 && int(draftFrom) < n {
		n = int(draftFrom)
	}
	if n <= 0 || p.Experts <= 0 {
		return nil
	}
	leading := int(max(p.LeadingDenseBlocks, 0))
	freq := int(p.MoeLayerFreq)
	step := int(p.MoeLayerStep)
	mlpOnly := make(map[int32]bool, len(p.MLPOnlyLayers))
	for _, l := range p.MLPOnlyLayers {
		mlpOnly[l] = true
	}
	hasFF := len(p.FeedForwardLayers) >= n
	var out []int32
	for i := 0; i < n; i++ {
		if i < leading || mlpOnly[int32(i)] {
			continue
		}
		if hasFF && p.FeedForwardLayers[i] <= 0 {
			continue
		}
		if freq > 1 && i%freq != 0 {
			continue
		}
		if step > 1 && (i+1)%step != 0 {
			continue
		}
		out = append(out, int32(i))
	}
	return out
}
