// Package build turns recipes into installs through sandboxed steps.
package build

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/pkg/build/sandbox"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/recipes"
	"github.com/lotekrelay/nebu/pkg/text"
)

const (
	// Ref value meaning the newest release in the feed
	Latest = "latest"
	// Build timeout when the recipe sets none
	DefaultTimeout = 2 * time.Hour
	// Variant id used when a recipe declares none
	DefaultVariant = "default"
	srcDir         = "src"
	outDir         = "out"
)

// Container CLIs tried in order when neither the recipe nor config names any
var defaultCLIs = []string{"podman", "docker", "nerdctl"}

var (
	// Returned when a recipe id is not known
	ErrUnknownRecipe = errors.New("unknown recipe")
	// Returned when a request names something the recipe lacks
	ErrSelection = errors.New("invalid build selection")
)

// Recipes ordered by id
type Registry struct {
	list []recipes.Recipe
	byID map[string]recipes.Recipe
}

// Indexes every recipe
func New(list []recipes.Recipe) (*Registry, error) {
	r := &Registry{byID: map[string]recipes.Recipe{}}
	for _, rc := range list {
		if rc.ID() == "" {
			return nil, fmt.Errorf("recipe without id")
		}
		if rc.RuntimeID() == "" {
			return nil, fmt.Errorf("recipe %s: runtime id required", rc.ID())
		}
		if strings.TrimSpace(rc.Binary()) == "" {
			return nil, fmt.Errorf("recipe %s: binary required", rc.ID())
		}
		if _, dup := r.byID[rc.ID()]; dup {
			return nil, fmt.Errorf("recipe %s: duplicate id", rc.ID())
		}
		for _, v := range rc.Variants() {
			if v.ID == "" || v.Applies == nil {
				return nil, fmt.Errorf("recipe %s: every variant needs an id and an applies rule", rc.ID())
			}
		}
		r.list = append(r.list, rc)
		r.byID[rc.ID()] = rc
	}
	sort.Slice(r.list, func(i, j int) bool { return r.list[i].ID() < r.list[j].ID() })
	return r, nil
}

// Lists recipes by id
func (r *Registry) List() []recipes.Recipe { return r.list }

// Returns one recipe by id
func (r *Registry) Get(id string) (recipes.Recipe, error) {
	rc, ok := r.byID[id]
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownRecipe, id)
	}
	return rc, nil
}

// Lists recipes of one runtime
func (r *Registry) ForRuntime(runtimeID string) []recipes.Recipe {
	var out []recipes.Recipe
	for _, rc := range r.list {
		if rc.RuntimeID() == runtimeID {
			out = append(out, rc)
		}
	}
	return out
}

// Build recipe and supported variants for the host.
func Describe(rc recipes.Recipe, profile *v1.HostProfile) *v1.Recipe {
	out := &v1.Recipe{
		Id:          rc.ID(),
		RuntimeId:   rc.RuntimeID(),
		Description: rc.Description(),
		Source:      rc.Source().String(),
		Tools:       rc.Tools(),
		Sandbox:     rc.Sandbox().Kind,
		SandboxClis: rc.Sandbox().CLIs,
		TimeoutMs:   uint32(Timeout(rc) / time.Millisecond),
	}
	for _, v := range rc.Vars() {
		out.Vars = append(out.Vars, &v1.Var{Name: v.Name, Label: v.Label, Default: v.Default, Description: v.Description, Choices: v.Choices})
	}
	for _, v := range rc.Variants() {
		pv := &v1.Variant{Id: v.ID, Description: v.Description, Tools: v.Tools, Requires: v.Requires}
		if v.Applies(profile) {
			pv.Vars = variantVars(v, profile)
		}
		out.Variants = append(out.Variants, pv)
	}
	for _, p := range rc.Patches() {
		out.Patches = append(out.Patches, &v1.Patch{Id: p.ID, Description: p.Description, Url: p.URL, Strip: uint32(p.Strip)})
	}
	return out
}

// Returns trimmed, nonempty variant variables.
func variantVars(v recipes.Variant, profile *v1.HostProfile) map[string]string {
	if v.Vars == nil {
		return nil
	}
	out := map[string]string{}
	for k, val := range v.Vars(profile) {
		if val = strings.TrimSpace(val); val != "" {
			out[k] = val
		}
	}
	return out
}

// Chooses the variant image, recipe image, or configured default, in that order.
func Image(rc recipes.Recipe, v recipes.Variant, defaults *v1.Builds) string {
	if v.Image != "" {
		return v.Image
	}
	if img := rc.Sandbox().Image; img != "" {
		return img
	}
	return defaults.GetImage()
}

// Chooses recipe CLIs, configured CLIs, or podman, docker, and nerdctl.
func CLIs(rc recipes.Recipe, defaults *v1.Builds) []string {
	if clis := rc.Sandbox().CLIs; len(clis) > 0 {
		return clis
	}
	if clis := defaults.GetCli(); len(clis) > 0 {
		return clis
	}
	return defaultCLIs
}

// Unique required tools in recipe order.
func allTools(rc recipes.Recipe) []string {
	var out []string
	seen := map[string]bool{}
	add := func(tools []string) {
		for _, t := range tools {
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	add(rc.Tools())
	for _, v := range rc.Variants() {
		add(v.Tools)
	}
	return out
}

// Returns the timeout for one build
func Timeout(rc recipes.Recipe) time.Duration {
	if t := rc.Timeout(); t > 0 {
		return t
	}
	return DefaultTimeout
}

// Returns the variants the host can take, in recipe order
func Variants(rc recipes.Recipe, profile *v1.HostProfile) []recipes.Variant {
	var out []recipes.Variant
	for _, v := range rc.Variants() {
		if v.Applies(profile) {
			out = append(out, v)
		}
	}
	return out
}

// Caller choices and site defaults for one build. Everything a recipe fixes is a default here: a request may name its
// own source, steps, environment, outputs, binary, patches and time limit
type Options struct {
	Variant string
	Vars    map[string]string
	Sandbox v1.SandboxKind
	Image   string
	Ref     string
	// Recipe patches the build leaves out, by id
	SkipPatches []string
	// A git repository cloned at the ref in place of the recipe's source, a URL or a GitHub owner/name
	Repo string
	// Steps run in place of the recipe's
	Steps []*v1.BuildStep
	// Environment variables every step runs with
	Env map[string]string
	// Paths copied out after the steps in place of the recipe's
	Outputs []string
	// The installed binary in place of the recipe's
	Binary string
	// Patches applied after the recipe's
	Patches []*v1.Patch
	// Longest the build may run, the recipe's limit when zero
	Timeout  time.Duration
	Defaults *v1.Builds
}

// Resolved build selection.
type Selection struct {
	Recipe  recipes.Recipe
	Variant recipes.Variant
	Vars    map[string]string
	Sandbox v1.SandboxKind
	// Chooses recipe CLIs, configured CLIs, or podman, docker, and nerdctl.
	CLIs  []string
	CLI   string
	Image string
	Ref   string
	Facts map[string]string
	// Patches the build applies, by id, the recipe's in recipe order and then the request's own
	Patches []string
	// Where the source comes from, the recipe's unless the request named a repository
	Source recipes.Source
	// The request's own steps, run in place of the recipe's when it gave any
	Custom []*v1.BuildStep
	// Environment variables every step runs with
	Env map[string]string
	// The request's own patches, applied after the recipe's
	Extra []recipes.Patch
	// Tools the chosen variant needs that the host lacks, under the host sandbox
	MissingTools []string
	// Tools any variant needs that the host lacks
	AbsentTools []string
	Unmet       []string
	profile     *v1.HostProfile
	overrides   map[string]string
	repo        string
	outputs     []string
	binary      string
	timeout     time.Duration
}

// A GitHub repository named as owner/name
var githubName = regexp.MustCompile(`^[\w-][\w.-]*/[\w.-]+$`)

// The source a build fetches: the recipe's, or the repository a request names, which git clones whatever host it is on
func sourceOf(rc recipes.Recipe, repo string) recipes.Source {
	if repo == "" {
		return rc.Source()
	}
	if githubName.MatchString(repo) {
		repo = "https://github.com/" + repo
	}
	return recipes.Source{Repo: repo}
}

// The steps the build runs, the request's own rendered over the build or else the recipe's
func (s *Selection) Steps(b *recipes.Build) ([]recipes.Step, error) {
	if len(s.Custom) == 0 {
		return s.Recipe.Steps(b), nil
	}
	return renderSteps(s.Custom, b)
}

// The steps in the form a request sends them: its own as given, or the recipe's for the selection with the build's
// directories left as the templates a build fills in
func (s *Selection) Templates(b *v1.Build, jobs int) []*v1.BuildStep {
	if len(s.Custom) > 0 {
		return s.Custom
	}
	bctx := &recipes.Build{Ref: b.GetRef(), Commit: b.GetCommit(), Variant: b.GetVariant(), Vars: b.GetVars(), Jobs: jobs, Host: s.profile, Root: "{{.Root}}", Src: "{{.Src}}", Out: "{{.Out}}"}
	var out []*v1.BuildStep
	for _, st := range s.Recipe.Steps(bctx) {
		out = append(out, &v1.BuildStep{Name: st.Name, Command: st.Command, Env: st.Env, Dir: st.Dir})
	}
	return out
}

// Paths under the source tree copied out after the steps, the request's or else the recipe's
func (s *Selection) Outputs() []string {
	if len(s.outputs) > 0 {
		return s.outputs
	}
	return s.Recipe.Outputs()
}

// The installed binary relative to the output directory, the request's or else the recipe's
func (s *Selection) Binary() string {
	if s.binary != "" {
		return s.binary
	}
	return strings.TrimSpace(s.Recipe.Binary())
}

// Longest the build may run, the request's limit or else the recipe's
func (s *Selection) Timeout() time.Duration {
	if s.timeout > 0 {
		return s.timeout
	}
	return Timeout(s.Recipe)
}

// Every patch the build knows, the recipe's and then the request's own
func (s *Selection) patches() []recipes.Patch {
	return append(append([]recipes.Patch(nil), s.Recipe.Patches()...), s.Extra...)
}

// addPatches validates caller patches and returns the ids of opt-in recipe patches enabled by empty entries.
func (s *Selection) addPatches(patches []*v1.Patch) (map[string]bool, error) {
	taken := map[string]bool{}
	optIn := map[string]bool{}
	for _, p := range s.Recipe.Patches() {
		if p.OptIn {
			optIn[p.ID] = true
			continue
		}
		taken[p.ID] = true
	}
	enabled := map[string]bool{}
	for i, p := range patches {
		id := strings.TrimSpace(p.GetId())
		if id == "" {
			id = fmt.Sprintf("request-%d", i+1)
		}
		url, content := strings.TrimSpace(p.GetUrl()), p.GetContent()
		if optIn[id] {
			if url != "" || strings.TrimSpace(content) != "" {
				return nil, fmt.Errorf("%w: patch %q is built in and takes no url or content", ErrSelection, id)
			}
			if enabled[id] {
				return nil, fmt.Errorf("%w: two patches are named %q", ErrSelection, id)
			}
			enabled[id] = true
			continue
		}
		if taken[id] {
			return nil, fmt.Errorf("%w: two patches are named %q", ErrSelection, id)
		}
		taken[id] = true
		if (url == "") == (strings.TrimSpace(content) == "") {
			return nil, fmt.Errorf("%w: patch %s needs a url or its content, one of the two", ErrSelection, id)
		}
		extra := recipes.Patch{ID: id, Description: p.GetDescription(), URL: url, Strip: int(p.GetStrip())}
		if url == "" {
			extra.Content = []byte(content)
			if _, err := parseUnified(extra.Content); err != nil {
				return nil, fmt.Errorf("%w: patch %s: %v", ErrSelection, id, err)
			}
		}
		s.Extra = append(s.Extra, extra)
	}
	return enabled, nil
}

// Evaluates variants, sandbox, tools, vars, and facts against the host
func Select(rc recipes.Recipe, profile *v1.HostProfile, opts Options) (*Selection, error) {
	sel := &Selection{Recipe: rc, profile: profile, Vars: map[string]string{}, Facts: map[string]string{}, overrides: opts.Vars}
	sel.repo = strings.TrimSpace(opts.Repo)
	sel.Source = sourceOf(rc, sel.repo)
	sel.Custom, sel.Env, sel.binary, sel.timeout = opts.Steps, opts.Env, strings.TrimSpace(opts.Binary), opts.Timeout
	for _, pattern := range opts.Outputs {
		if pattern = strings.TrimSpace(pattern); pattern != "" {
			sel.outputs = append(sel.outputs, pattern)
		}
	}
	sel.Sandbox = rc.Sandbox().Kind
	if k := opts.Defaults.GetSandbox(); k != v1.SandboxKind_SANDBOX_KIND_UNSPECIFIED {
		sel.Sandbox = k
	}
	if opts.Sandbox != v1.SandboxKind_SANDBOX_KIND_UNSPECIFIED {
		sel.Sandbox = opts.Sandbox
	}
	if sel.Sandbox == v1.SandboxKind_SANDBOX_KIND_UNSPECIFIED {
		sel.Sandbox = v1.SandboxKind_SANDBOX_KIND_HOST
	}
	if err := sel.pickVariant(opts.Variant); err != nil {
		return nil, err
	}
	sel.Ref = strings.TrimSpace(opts.Ref)
	if sel.Ref == "" && sel.Source.Releases != "" {
		sel.Ref = Latest
	}
	sel.resolveVars()
	enabled, err := sel.addPatches(opts.Patches)
	if err != nil {
		return nil, err
	}
	if err := sel.pickPatches(opts.SkipPatches, enabled); err != nil {
		return nil, err
	}
	if err := checkSteps(sel.Custom, sel.Env); err != nil {
		return nil, err
	}
	sel.CLIs = CLIs(rc, opts.Defaults)
	sel.CLI, _ = sandbox.Detect(sel.CLIs)
	sel.AbsentTools = sandbox.MissingTools(allTools(rc))
	if sel.Sandbox == v1.SandboxKind_SANDBOX_KIND_OCI {
		sel.Image = Image(rc, sel.Variant, opts.Defaults)
		if opts.Image != "" {
			sel.Image = opts.Image
		}
		if sel.CLI == "" {
			sel.Unmet = append(sel.Unmet, "no container cli among "+strings.Join(sel.CLIs, ", "))
		}
		if sel.Image == "" {
			sel.Unmet = append(sel.Unmet, "no container image, pass --image or set builds.image")
		}
	} else if len(sel.Custom) == 0 {
		// The recipe's tools are what its own steps call, and a request's steps call whatever they like
		sel.MissingTools = sandbox.MissingTools(append(append([]string(nil), rc.Tools()...), sel.Variant.Tools...))
		if len(sel.MissingTools) > 0 {
			sel.Unmet = append(sel.Unmet, "missing tools "+strings.Join(sel.MissingTools, ", "))
		}
	}
	src := sel.Source
	if src.Repo != "" && src.Archive == nil {
		if missing := sandbox.MissingTools([]string{"git"}); len(missing) > 0 {
			sel.Unmet = append(sel.Unmet, "git is needed on the host to clone the source")
		}
	}
	sel.Facts = hashFacts(profile, rc.Facts())
	return sel, nil
}

// Combines recipe defaults, caller overrides, and variant values, in that order.
func (s *Selection) resolveVars() {
	s.Vars = map[string]string{}
	for _, v := range s.Recipe.Vars() {
		s.Vars[v.Name] = strings.TrimSpace(v.Default)
	}
	for k, v := range s.overrides {
		s.Vars[k] = strings.TrimSpace(v)
	}
	if s.Variant.Vars != nil {
		for k, v := range s.Variant.Vars(s.profile) {
			s.Vars[k] = strings.TrimSpace(v)
		}
	}
}

// pickPatches keeps default recipe patches not skipped, opt-in recipe patches explicitly enabled, and caller patches.
func (s *Selection) pickPatches(skip []string, enabled map[string]bool) error {
	left := map[string]bool{}
	for _, id := range skip {
		left[strings.TrimSpace(id)] = true
	}
	s.Patches = nil
	for _, p := range s.Recipe.Patches() {
		if left[p.ID] {
			delete(left, p.ID)
			continue
		}
		if p.OptIn && !enabled[p.ID] {
			continue
		}
		s.Patches = append(s.Patches, p.ID)
	}
	for id := range left {
		return fmt.Errorf("%w: recipe %s has no patch %q", ErrSelection, s.Recipe.ID(), id)
	}
	for _, p := range s.Extra {
		s.Patches = append(s.Patches, p.ID)
	}
	return nil
}

func (s *Selection) pickVariant(want string) error {
	rc := s.Recipe
	variants := rc.Variants()
	if len(variants) == 0 {
		if want != "" && want != DefaultVariant {
			return fmt.Errorf("%w: recipe %s has no variants", ErrSelection, rc.ID())
		}
		s.Variant = recipes.Variant{ID: DefaultVariant, Applies: func(*v1.HostProfile) bool { return true }}
		return nil
	}
	if want != "" {
		for _, v := range variants {
			if v.ID == want {
				s.Variant = v
				return nil
			}
		}
		return fmt.Errorf("%w: recipe %s has no variant %q", ErrSelection, rc.ID(), want)
	}
	var first *recipes.Variant
	for i := range variants {
		v := variants[i]
		if !v.Applies(s.profile) {
			continue
		}
		if first == nil {
			first = &v
		}
		if s.Sandbox != v1.SandboxKind_SANDBOX_KIND_HOST || len(sandbox.MissingTools(append(append([]string(nil), rc.Tools()...), v.Tools...))) == 0 {
			s.Variant = v
			return nil
		}
	}
	if first == nil {
		return fmt.Errorf("%w: no variant of recipe %s matches this host, pass --variant", ErrSelection, rc.ID())
	}
	s.Variant = *first
	return nil
}

// Reports the selection for the API
func (s *Selection) Status() *v1.RecipeStatus {
	return &v1.RecipeStatus{
		Recipe:       Describe(s.Recipe, s.profile),
		Variant:      s.Variant.ID,
		MissingTools: s.MissingTools,
		AbsentTools:  s.AbsentTools,
		Sandbox:      s.Sandbox,
		SandboxCli:   s.CLI,
		Unmet:        s.Unmet,
		Vars:         s.Vars,
	}
}

// Returns why the selection cannot run, nil when it can
func (s *Selection) Err() error {
	if len(s.Unmet) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrSelection, strings.Join(s.Unmet, ". "))
}

// Collects the host and device facts folded into the hash
func hashFacts(profile *v1.HostProfile, keys []string) map[string]string {
	out := map[string]string{}
	for _, key := range keys {
		if v, ok := profile.GetFacts()[key]; ok {
			out[key] = v
			continue
		}
		var values []string
		for _, d := range profile.GetDevices() {
			switch key {
			case "device.vendor":
				values = append(values, d.GetVendor())
			case "device.name":
				values = append(values, d.GetName())
			case "device.kind":
				values = append(values, text.Enum(d.GetKind()))
			default:
				if v, ok := d.GetFacts()[strings.TrimPrefix(key, "device.")]; ok {
					values = append(values, v)
				}
			}
		}
		if len(values) > 0 {
			sort.Strings(values)
			out[key] = strings.Join(values, ",")
		}
	}
	return out
}
