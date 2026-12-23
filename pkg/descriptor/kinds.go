package descriptor

import v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"

// Kinds returns every ModelKind a descriptor declares: the repeated kinds list when present, else its primary kind.
func Kinds(d *v1.Descriptor) []v1.ModelKind {
	if len(d.GetKinds()) > 0 {
		return d.GetKinds()
	}
	return []v1.ModelKind{d.GetKind()}
}

// WithKinds stores a descriptor's kinds: the first as its primary Kind, and all of them in Kinds when more than one.
func WithKinds(d *v1.Descriptor, kinds []v1.ModelKind) {
	if len(kinds) == 0 {
		d.Kind, d.Kinds = v1.ModelKind_MODEL_KIND_UNSPECIFIED, nil
		return
	}
	d.Kind, d.Kinds = kinds[0], nil
	if len(kinds) > 1 {
		d.Kinds = kinds
	}
}
