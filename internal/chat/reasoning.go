package chat

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/nebu/pkg/chattemplate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Thinking budgets at or above which an anthropic request asks for low, medium and high effort
const (
	effortLowBudget    = 1024
	effortMediumBudget = 2048
	effortHighBudget   = 4096
)

// What a request asks of the model's reasoning
type reasoningAsk struct {
	// The effort level asked, empty when none is
	effort string
	// Thinking asked off, or asked on by an explicit enable
	off, on bool
}

// What an anthropic thinking setting and output effort ask, an effort only when named or budgeted
func antAsk(thinking, output json.RawMessage) reasoningAsk {
	var th struct {
		Type   string  `json:"type"`
		Budget float64 `json:"budget_tokens"`
	}
	var out struct {
		Effort string `json:"effort"`
	}
	json.Unmarshal(thinking, &th)
	json.Unmarshal(output, &out)
	if th.Type == "disabled" {
		return reasoningAsk{off: true}
	}
	ask := reasoningAsk{effort: out.Effort, on: th.Type == "enabled"}
	if ask.on && ask.effort == "" && th.Budget > 0 {
		ask.effort = budgetEffort(th.Budget)
	}
	return ask
}

// The effort level a thinking budget asks for
func budgetEffort(budget float64) string {
	switch {
	case budget >= effortHighBudget:
		return "high"
	case budget >= effortMediumBudget:
		return "medium"
	case budget >= effortLowBudget:
		return "low"
	}
	return "minimal"
}

// Chat completions fields an anthropic reasoning ask becomes for the serving template, as asked when none was read
func antReasoning(req *Request, tpl *v1.ChatTemplate) (map[string]json.RawMessage, error) {
	ask := antAsk(req.Extra["thinking"], req.Extra["output_config"])
	mapped := map[string]json.RawMessage{}
	if tpl == nil {
		if ask.off {
			ask.effort = "none"
		}
		if ask.effort != "" {
			mapped["reasoning_effort"] = appendStr(nil, ask.effort)
		}
		return mapped, nil
	}
	if !ask.off && !ask.on && ask.effort == "" {
		return mapped, nil
	}
	if !rendered(tpl) {
		return nil, unrendered(req.Model, tpl)
	}
	switch {
	case ask.off && tpl.GetThinking() == v1.Thinking_THINKING_SWITCHED:
		return mapped, setSwitch(req.Extra, mapped, tpl.GetThinkingSwitch(), false)
	case ask.off && tpl.GetReadsEffort() && slices.Contains(tpl.GetEfforts(), "none"):
		mapped["reasoning_effort"] = appendStr(nil, "none")
		return mapped, nil
	case ask.off && tpl.GetThinking() == v1.Thinking_THINKING_ALWAYS:
		return nil, bad("thinking cannot be disabled for model %s. Its chat template has no option to disable reasoning.", req.Model)
	case ask.off:
		return mapped, nil
	case ask.on && tpl.GetThinking() == v1.Thinking_THINKING_SWITCHED:
		if err := setSwitch(req.Extra, mapped, tpl.GetThinkingSwitch(), true); err != nil {
			return nil, err
		}
	}
	if ask.effort == "" {
		return mapped, nil
	}
	level, err := nearestEffort(req.Model, ask.effort, tpl)
	if err != nil {
		return nil, err
	}
	if level != "" {
		mapped["reasoning_effort"] = appendStr(nil, level)
	}
	return mapped, nil
}

// The taken level nearest an asked one, the next higher first, else the highest below, empty when none
func nearestEffort(model, asked string, tpl *v1.ChatTemplate) (string, error) {
	taken := tpl.GetEfforts()
	switch {
	case !tpl.GetReadsEffort():
		return "", nil
	case slices.Contains(taken, asked):
		return asked, nil
	}
	levels := chattemplate.EffortLevels
	at := slices.Index(levels, asked)
	if at < 0 {
		return "", bad("effort %s is not a reasoning effort level, the levels are %s, and model %s takes %s", asked, strings.Join(levels, ", "), model, levelList(taken))
	}
	for _, l := range levels[at+1:] {
		if slices.Contains(taken, l) {
			return l, nil
		}
	}
	for i := at - 1; i >= 0; i-- {
		if slices.Contains(taken, levels[i]) {
			return levels[i], nil
		}
	}
	return "", nil
}

// Refuses a reasoning_effort the template behind the endpoint does not take, turning none or reasoning.enabled into the template's thinking switch
func FitEffort(req *Request, tpl *v1.ChatTemplate) (bool, error) {
	if tpl == nil || req.Kind != Chat && req.Kind != Count {
		return false, nil
	}
	var ro struct {
		Enabled *bool  `json:"enabled"`
		Effort  string `json:"effort"`
	}
	hasObj := false
	if raw, ok := req.Extra["reasoning"]; ok && len(raw) > 0 && raw[0] == '{' {
		if json.Unmarshal(raw, &ro) == nil && (ro.Enabled != nil || ro.Effort != "") {
			hasObj = true
		}
	}
	var effort string
	if raw, ok := req.Extra["reasoning_effort"]; ok {
		json.Unmarshal(raw, &effort)
	}
	if !hasObj && effort == "" {
		return false, nil
	}
	if !rendered(tpl) {
		return false, unrendered(req.Model, tpl)
	}
	if hasObj {
		delete(req.Extra, "reasoning")
		if ro.Enabled != nil && !*ro.Enabled {
			delete(req.Extra, "reasoning_effort")
			return disableThinking(req, tpl, true)
		}
		if ro.Enabled != nil && *ro.Enabled && tpl.GetThinking() == v1.Thinking_THINKING_SWITCHED {
			mapped := map[string]json.RawMessage{}
			if err := setSwitch(req.Extra, mapped, tpl.GetThinkingSwitch(), true); err != nil {
				return false, err
			}
			req.Extra = mergeExtra(req.Extra, mapped)
		}
		if ro.Effort != "" && effort == "" {
			effort = ro.Effort
			if effort != "none" {
				req.Extra = mergeExtra(req.Extra, map[string]json.RawMessage{"reasoning_effort": appendStr(nil, effort)})
			}
		}
		if effort == "" {
			return true, nil
		}
	}
	if effort == "none" {
		return disableThinking(req, tpl, hasObj)
	}
	if !tpl.GetReadsEffort() || slices.Contains(tpl.GetEfforts(), effort) {
		return hasObj, nil
	}
	return false, bad("reasoning_effort %s is not a level model %s takes, it takes %s", effort, req.Model, levelList(tpl.GetEfforts()))
}

// Translates a request to turn thinking off for the template behind the endpoint, refusing when the template always thinks
func disableThinking(req *Request, tpl *v1.ChatTemplate, changed bool) (bool, error) {
	switch {
	case tpl.GetThinking() == v1.Thinking_THINKING_SWITCHED:
		mapped := map[string]json.RawMessage{}
		if err := setSwitch(req.Extra, mapped, tpl.GetThinkingSwitch(), false); err != nil {
			return false, err
		}
		delete(req.Extra, "reasoning_effort")
		req.Extra = mergeExtra(req.Extra, mapped)
		return true, nil
	case tpl.GetReadsEffort() && slices.Contains(tpl.GetEfforts(), "none"):
		if _, ok := req.Extra["reasoning_effort"]; !ok {
			req.Extra = mergeExtra(req.Extra, map[string]json.RawMessage{"reasoning_effort": appendStr(nil, "none")})
			return true, nil
		}
		return changed, nil
	case tpl.GetThinking() == v1.Thinking_THINKING_ALWAYS:
		return false, bad("reasoning_effort none is unsupported for model %s. Its chat template has no option to disable reasoning.", req.Model)
	}
	return changed, nil
}

// Rewrites Ollama's think setting into OpenAI reasoning fields so FitEffort or a downstream provider honors it
func crossOllamaThink(req *Request) {
	raw, ok := req.Extra["think"]
	if !ok {
		return
	}
	delete(req.Extra, "think")
	var on bool
	if json.Unmarshal(raw, &on) == nil {
		if !on {
			req.Extra = mergeExtra(req.Extra, map[string]json.RawMessage{"reasoning_effort": appendStr(nil, "none")})
		} else {
			req.Extra = mergeExtra(req.Extra, map[string]json.RawMessage{"reasoning": json.RawMessage(`{"enabled":true}`)})
		}
		return
	}
	var level string
	if json.Unmarshal(raw, &level) == nil && level != "" {
		req.Extra = mergeExtra(req.Extra, map[string]json.RawMessage{"reasoning_effort": appendStr(nil, level)})
	}
}

// Drops unmapped fields for a strict Anthropic runtime while translating reasoning controls into thinking and output_config
func ToAnthropic(req *Request) {
	mapped := map[string]json.RawMessage{}
	var effort string
	if raw, ok := req.Extra["reasoning_effort"]; ok {
		json.Unmarshal(raw, &effort)
	}
	var ro struct {
		Enabled *bool  `json:"enabled"`
		Effort  string `json:"effort"`
	}
	if raw, ok := req.Extra["reasoning"]; ok && len(raw) > 0 && raw[0] == '{' {
		json.Unmarshal(raw, &ro)
	}
	if effort == "" && ro.Effort != "" {
		effort = ro.Effort
	}
	switch {
	case effort == "none" || (ro.Enabled != nil && !*ro.Enabled):
		mapped["thinking"] = json.RawMessage(`{"type":"disabled"}`)
	default:
		if ro.Enabled != nil && *ro.Enabled {
			mapped["thinking"] = json.RawMessage(`{"type":"adaptive"}`)
		}
		if effort != "" {
			mapped["output_config"] = json.RawMessage(`{"effort":` + string(appendStr(nil, effort)) + `}`)
		}
	}
	DropExtras(req)
	if len(mapped) > 0 {
		req.Extra = mapped
	}
}

// Whether a render of the template found how it takes reasoning settings
func rendered(tpl *v1.ChatTemplate) bool {
	return tpl.GetReasoningError() == "" && tpl.GetThinking() != v1.Thinking_THINKING_UNSPECIFIED
}

// The refusal of a reasoning setting the gateway could not check because the template did not render
func unrendered(model string, tpl *v1.ChatTemplate) error {
	why := tpl.GetReasoningError()
	if why == "" {
		why = "the endpoint carries no render of it"
	}
	return bad("model %s has a chat template the gateway could not render to check reasoning settings against, %s", model, why)
}

// The levels a template takes as a list, or that it takes none of them
func levelList(taken []string) string {
	if len(taken) == 0 {
		return "none of " + strings.Join(chattemplate.EffortLevels, ", ")
	}
	return strings.Join(taken, ", ")
}

// Writes chat_template_kwargs with the switch variable set, keeping the variables the client set
func setSwitch(extra, mapped map[string]json.RawMessage, name string, value bool) error {
	kwargs := map[string]json.RawMessage{}
	if raw, ok := extra["chat_template_kwargs"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &kwargs); err != nil {
			return bad("chat_template_kwargs must be an object to carry %s", name)
		}
	}
	kwargs[name] = json.RawMessage(strconv.FormatBool(value))
	b, err := json.Marshal(kwargs)
	if err != nil {
		return bad("chat_template_kwargs: %v", err)
	}
	mapped["chat_template_kwargs"] = b
	return nil
}
