package voices

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// The setting a route lists when its model takes a speaking rate among its settings. A voice for such a model
// keeps its rate there.
const speedSetting = "speed"

// The setting of a name among the ones a route lists.
func settingOf(params []*v1.Param, name string) *v1.Param {
	for _, p := range params {
		if p.GetName() == name {
			return p
		}
	}
	return nil
}

// Tidies a voice's settings against the ones its route lists: its rate goes among them where the route lists one,
// and a setting left empty is dropped. Every value is kept as it was written.
func tidySettings(v *v1.Voice, params []*v1.Param) {
	if len(params) == 0 {
		return
	}
	if rate := settingOf(params, speedSetting); rate != nil && v.GetSpeed() != 0 {
		if _, set := v.GetParams()[speedSetting]; !set && v.GetSpeed() != 1 {
			if v.Params == nil {
				v.Params = map[string]string{}
			}
			v.Params[speedSetting] = strconv.FormatFloat(v.GetSpeed(), 'g', -1, 64)
		}
		v.Speed = 0
	}
	for _, name := range slices.Sorted(maps.Keys(v.GetParams())) {
		p := settingOf(params, name)
		if p == nil {
			continue
		}
		value := strings.TrimSpace(v.Params[name])
		if value == "" {
			delete(v.Params, name)
			continue
		}
		if p.GetType() == v1.ParamType_PARAM_TYPE_BOOL {
			value = strings.ToLower(value)
		}
		v.Params[name] = value
	}
}

// A setting as its type: a whole number, a number, a switch or a string. One the route does not list is a number
// or a switch where it reads as one.
func settingValue(p *v1.Param, s string) any {
	if p == nil {
		return paramValue(s)
	}
	trimmed := strings.TrimSpace(s)
	switch p.GetType() {
	case v1.ParamType_PARAM_TYPE_INT:
		if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return n
		}
		if n, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return n
		}
	case v1.ParamType_PARAM_TYPE_FLOAT:
		if n, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return n
		}
	case v1.ParamType_PARAM_TYPE_BOOL:
		switch strings.ToLower(trimmed) {
		case "true":
			return true
		case "false":
			return false
		}
	}
	return s
}

// The settings a voice's route lists, none while it is not ready.
func (m *Manager) settings(ctx context.Context, model string) []*v1.Param {
	if m.Speech == nil || model == "" {
		return nil
	}
	params, _ := m.Speech.Settings(ctx, model)
	return params
}

// A setting as the gateway's voices path lists it.
type Setting struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	// string, int, float or bool
	Type string `json:"type"`
	// What holds while the setting is unset
	Default     string `json:"default,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
	// Zero when unbounded
	Min         float64       `json:"min,omitempty"`
	Max         float64       `json:"max,omitempty"`
	Step        float64       `json:"step,omitempty"`
	Choices     []string      `json:"choices,omitempty"`
	Unit        string        `json:"unit,omitempty"`
	Group       string        `json:"group,omitempty"`
	Advanced    bool          `json:"advanced,omitempty"`
	Description string        `json:"description,omitempty"`
	Names       []SettingName `json:"names,omitempty"`
}

// A number that stands for a state, such as -1 for no limit.
type SettingName struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

var settingTypes = map[v1.ParamType]string{
	v1.ParamType_PARAM_TYPE_STRING: "string", v1.ParamType_PARAM_TYPE_INT: "int", v1.ParamType_PARAM_TYPE_FLOAT: "float",
	v1.ParamType_PARAM_TYPE_BOOL: "bool", v1.ParamType_PARAM_TYPE_PATH: "string",
}

// A route's settings as the voices path answers them.
func SettingsOf(params []*v1.Param) []Setting {
	out := make([]Setting, 0, len(params))
	for _, p := range params {
		s := Setting{Name: p.GetName(), Label: p.GetLabel(), Type: settingTypes[p.GetType()], Default: p.GetDefault(), Placeholder: p.GetPlaceholder(),
			Min: p.GetMin(), Max: p.GetMax(), Step: p.GetStep(), Choices: p.GetChoices(), Unit: p.GetUnit(), Group: p.GetGroup(), Advanced: p.GetAdvanced(), Description: p.GetDescription()}
		if s.Type == "" {
			s.Type = "string"
		}
		for _, n := range p.GetNames() {
			s.Names = append(s.Names, SettingName{Value: n.GetValue(), Label: n.GetLabel()})
		}
		out = append(out, s)
	}
	return out
}

// The settings the voices path answered.
func paramsOf(settings []Setting) []*v1.Param {
	out := make([]*v1.Param, 0, len(settings))
	for _, s := range settings {
		p := &v1.Param{Name: s.Name, Label: s.Label, Type: v1.ParamType_PARAM_TYPE_STRING, Default: s.Default, Placeholder: s.Placeholder,
			Min: s.Min, Max: s.Max, Step: s.Step, Choices: s.Choices, Unit: s.Unit, Group: s.Group, Advanced: s.Advanced, Description: s.Description}
		for kind, name := range settingTypes {
			if name == s.Type && kind != v1.ParamType_PARAM_TYPE_PATH {
				p.Type = kind
			}
		}
		for _, n := range s.Names {
			p.Names = append(p.Names, &v1.ParamName{Value: n.Value, Label: n.Label})
		}
		out = append(out, p)
	}
	return out
}
