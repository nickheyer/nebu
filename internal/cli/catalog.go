package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/text"
)

func runDoctor(ctx context.Context, e *env, args []string) error {
	if _, err := e.parse(e.flags("doctor"), args, 0, 0, "doctor"); err != nil {
		return err
	}
	resp, err := e.cl.host.Doctor(ctx, connect.NewRequest(&v1.DoctorRequest{}))
	if err != nil {
		return err
	}
	return e.done(e.follow(ctx, resp.Msg.GetTask().GetId()))
}

func runHost(ctx context.Context, e *env, args []string) error {
	fs := e.flags("host")
	refresh := fs.Bool("refresh", false, "probe again instead of using the cached profile")
	compactFlag := fs.Bool("compact", false, "return compact topology and memory summaries")
	var fields multi
	fs.Var(&fields, "field", "select top-level profile section, comma separated or repeatable (devices, pools, storage, numa, memory, gpu_topology, telemetry, processes, probes, facts)")
	label := fs.String("label", "", "host display name. Set an empty value to use the hostname.")
	if _, err := e.parse(fs, args, 0, 0, "host [--refresh] [--compact] [--field F]... [--label NAME]"); err != nil {
		return err
	}
	// An explicit flag sets the label, including an empty value
	labelSet := false
	fs.Visit(func(f *flag.Flag) { labelSet = labelSet || f.Name == "label" })
	current, err := e.cl.settings.GetSettings(ctx, connect.NewRequest(&v1.GetSettingsRequest{}))
	if err != nil {
		return err
	}
	settings := current.Msg.GetSettings()
	if labelSet {
		settings.HostLabel = *label
		saved, err := e.cl.settings.UpdateSettings(ctx, connect.NewRequest(&v1.UpdateSettingsRequest{Settings: settings}))
		if err != nil {
			return err
		}
		settings = saved.Msg.GetSettings()
	}
	resp, err := e.cl.host.GetProfile(ctx, connect.NewRequest(&v1.GetProfileRequest{
		Refresh: *refresh,
		Compact: *compactFlag,
		Fields:  parseCSVStrings(fields),
	}))
	if err != nil {
		return err
	}
	p := resp.Msg.GetProfile()
	return e.print(resp.Msg, func(w io.Writer) {
		if l := settings.GetHostLabel(); l != "" {
			fmt.Fprintf(w, "%s (%s) %s/%s\n", l, p.GetHostname(), p.GetOs(), p.GetArch())
		} else {
			fmt.Fprintf(w, "%s %s/%s\n", p.GetHostname(), p.GetOs(), p.GetArch())
		}
		section(w, "devices")
		var rows [][]string
		for _, d := range p.GetDevices() {
			rows = append(rows, []string{d.GetId(), text.Enum(d.GetKind()), d.GetVendor(), d.GetName(), estimate.Human(d.GetMemoryTotalBytes()), devicePCIeText(d), compact(d.GetFacts())})
		}
		table(w, []string{"ID", "KIND", "VENDOR", "NAME", "MEMORY", "PCIE", "FACTS"}, rows)
		section(w, "pools")
		rows = nil
		for _, pl := range p.GetPools() {
			rows = append(rows, []string{pl.GetId(), text.Enum(pl.GetKind()), pl.GetDeviceId(), estimate.Human(pl.GetTotalBytes()), estimate.Human(pl.GetFreeBytes())})
		}
		table(w, []string{"ID", "KIND", "DEVICE", "TOTAL", "FREE"}, rows)
		section(w, "storage")
		rows = nil
		for _, st := range p.GetStorage() {
			rows = append(rows, []string{st.GetPath(), st.GetFilesystem(), estimate.Human(st.GetTotalBytes()), estimate.Human(st.GetFreeBytes()), strings.Join(st.GetUses(), " ")})
		}
		table(w, []string{"MOUNT", "FS", "TOTAL", "FREE", "USED BY"}, rows)
		if mem := p.GetMemory(); mem != nil {
			section(w, "memory")
			var mRows [][]string
			if mem.GetPopulatedDimms() > 0 || mem.GetTotalSlots() > 0 {
				dimmStr := strconv.FormatUint(uint64(mem.GetPopulatedDimms()), 10)
				if mem.GetTotalSlots() > 0 {
					dimmStr = fmt.Sprintf("%d/%d populated", mem.GetPopulatedDimms(), mem.GetTotalSlots())
				}
				mRows = append(mRows, []string{"dimms", dimmStr})
			}
			if mem.GetMemoryType() != "" || mem.GetConfiguredSpeedMts() > 0 {
				spec := strings.TrimSpace(mem.GetMemoryType())
				if mem.GetConfiguredSpeedMts() > 0 {
					speed := fmt.Sprintf("%d MT/s", mem.GetConfiguredSpeedMts())
					if spec != "" {
						spec += " @ " + speed
					} else {
						spec = speed
					}
				}
				mRows = append(mRows, []string{"speed", spec})
			}
			if mem.GetChannelsPerSocket() > 0 || mem.GetSockets() > 0 {
				ch := fmt.Sprintf("%d ch/socket", mem.GetChannelsPerSocket())
				if mem.GetSockets() > 0 {
					ch += fmt.Sprintf(" x %d socket(s)", mem.GetSockets())
				}
				mRows = append(mRows, []string{"channels", ch})
			}
			if mem.GetTheoreticalBandwidthGbps() > 0 {
				bw := fmt.Sprintf("%.1f GB/s total", mem.GetTheoreticalBandwidthGbps())
				if mem.GetPerSocketBandwidthGbps() > 0 && mem.GetSockets() > 1 {
					bw += fmt.Sprintf(" (%.1f GB/s/socket)", mem.GetPerSocketBandwidthGbps())
				}
				mRows = append(mRows, []string{"bandwidth", bw})
			}
			if mem.GetPopulatedDimms() > 0 {
				mRows = append(mRows, []string{"ecc", yes(mem.GetEccEnabled())})
			}
			if mem.GetSource() != "" {
				mRows = append(mRows, []string{"source", mem.GetSource()})
			}
			if mem.GetUnavailableReason() != "" {
				mRows = append(mRows, []string{"status", mem.GetUnavailableReason()})
			}
			table(w, nil, mRows)
		}
		if numa := p.GetNuma(); numa != nil && len(numa.GetNodes()) > 0 {
			section(w, "numa")
			rows = nil
			var ccdRows [][]string
			hasDistances := len(numa.GetNodes()) > 1
			for _, n := range numa.GetNodes() {
				nodeID := strconv.FormatUint(uint64(n.GetId()), 10)
				cpusRange := n.GetCpusRange()
				if cpusRange == "" {
					cpusRange = affinity.FormatList(n.GetCpus())
				}
				physRange := n.GetPhysicalCpusRange()
				if physRange == "" {
					physRange = affinity.FormatList(n.GetPhysicalCpus())
				}
				avail := "-"
				if n.GetMemoryAvailableBytes() > 0 {
					avail = estimate.Human(n.GetMemoryAvailableBytes())
				}
				domSummary := n.GetCacheDomainSummary()
				if domSummary == "" {
					domSummary = cacheDomainSummary(n.GetCacheDomains())
				}
				row := []string{
					nodeID,
					orDash(cpusRange),
					orDash(physRange),
					domSummary,
					estimate.Human(n.GetMemoryTotalBytes()),
					avail,
					estimate.Human(n.GetMemoryFreeBytes()),
				}
				if hasDistances {
					row = append(row, formatUint32List(n.GetDistances()))
				}
				rows = append(rows, row)
				for _, dom := range n.GetCacheDomains() {
					l3 := "-"
					if dom.GetSizeBytes() > 0 {
						l3 = estimate.Human(dom.GetSizeBytes())
					}
					dCPUs := dom.GetCpusRange()
					if dCPUs == "" {
						dCPUs = affinity.FormatList(dom.GetCpus())
					}
					dPhys := dom.GetPhysicalCpusRange()
					if dPhys == "" {
						dPhys = affinity.FormatList(dom.GetPhysicalCpus())
					}
					ccdRows = append(ccdRows, []string{
						nodeID,
						strconv.FormatUint(uint64(dom.GetId()), 10),
						l3,
						orDash(dCPUs),
						orDash(dPhys),
					})
				}
			}
			headers := []string{"NODE", "CPUS", "PHYSICAL CPUS", "CACHE DOMAINS", "TOTAL", "AVAILABLE", "FREE"}
			if hasDistances {
				headers = append(headers, "DISTANCES")
			}
			table(w, headers, rows)
			if len(ccdRows) > 0 {
				section(w, "cache domains")
				table(w, []string{"NODE", "DOMAIN", "L3", "CPUS", "PHYSICAL CPUS"}, ccdRows)
			}
			cpuPerm := "permitted"
			if !numa.GetCpuAffinityPermitted() {
				cpuPerm = "blocked: " + numa.GetCpuAffinityError()
			}
			memPerm := "permitted"
			if !numa.GetMemoryPolicyPermitted() {
				memPerm = "blocked: " + numa.GetMemoryPolicyError()
			}
			fmt.Fprintf(w, "sched_setaffinity: %s | set_mempolicy: %s\n", cpuPerm, memPerm)
		}
		if len(p.GetGpuTopology()) > 0 {
			section(w, "gpu topology")
			rows = nil
			for _, g := range p.GetGpuTopology() {
				numaNode := "-"
				if g.GetNumaNode() >= 0 {
					numaNode = strconv.FormatInt(int64(g.GetNumaNode()), 10)
				}
				rows = append(rows, []string{
					g.GetDeviceId(),
					orDash(g.GetPciBusId()),
					numaNode,
					orDash(g.GetLocalCpusRange()),
					orDash(g.GetPcieRootComplex()),
					orDash(formatPeerLinks(g.GetPeerLinks())),
				})
			}
			table(w, []string{"DEVICE", "PCI BUS", "NUMA", "LOCAL CPUS", "ROOT COMPLEX", "PEER LINKS"}, rows)
		}
		if tel := p.GetTelemetry(); tel != nil {
			section(w, "telemetry")
			var tRows [][]string
			if tel.GetPerfAvailable() {
				scope := "user counters"
				if tel.GetPerfKernelCounters() {
					scope = "kernel + user counters"
				}
				val := fmt.Sprintf("available (%s, %s)", orDash(tel.GetPerfBackend()), scope)
				if tel.GetPerfBinary() != "" {
					val += " [" + tel.GetPerfBinary() + "]"
				}
				tRows = append(tRows, []string{"perf", val})
			} else {
				val := orDash(tel.GetPerfUnavailableReason())
				if tel.GetPerfHint() != "" {
					val += " — " + tel.GetPerfHint()
				}
				tRows = append(tRows, []string{"perf", "unavailable: " + val})
			}
			if tel.GetPcieThroughputAvailable() {
				tRows = append(tRows, []string{"pcie throughput", "available (NVML)"})
			} else if tel.GetPcieUnavailableReason() != "" {
				tRows = append(tRows, []string{"pcie throughput", "unavailable: " + tel.GetPcieUnavailableReason()})
			} else if tel.GetNvmlAvailable() {
				tRows = append(tRows, []string{"pcie throughput", "unavailable"})
			}
			table(w, nil, tRows)
		}
		if len(p.GetProcesses()) > 0 {
			section(w, "processes")
			rows = nil
			for _, pu := range p.GetProcesses() {
				rows = append(rows, []string{strconv.Itoa(int(pu.GetPid())), pu.GetCommand(), pu.GetDeviceId(), estimate.Human(pu.GetBytes()), pu.GetInstanceName()})
			}
			table(w, []string{"PID", "COMMAND", "DEVICE", "MEMORY", "INSTANCE"}, rows)
		}
		if len(p.GetProbes()) > 0 {
			section(w, "probes")
			rows = nil
			for _, pr := range p.GetProbes() {
				rows = append(rows, []string{pr.GetProbeId(), text.Enum(pr.GetStatus()), pr.GetDetail()})
			}
			table(w, []string{"ID", "STATUS", "DETAIL"}, rows)
		}
	})
}

// Reads a kind as its short name, such as huggingface or oci, or the full enum name
func parseSourceKind(s string) (v1.SourceKind, error) {
	name := strings.ToUpper(strings.TrimSpace(s))
	if !strings.HasPrefix(name, "SOURCE_KIND_") {
		name = "SOURCE_KIND_" + name
	}
	n, ok := v1.SourceKind_value[name]
	if !ok || n == 0 {
		return 0, fmt.Errorf("unknown provider %q, one of %s", s, strings.Join(sourceKinds(), ", "))
	}
	return v1.SourceKind(n), nil
}

// Every kind by short name, in enum order
func sourceKinds() []string {
	values := v1.SourceKind(0).Descriptor().Values()
	out := make([]string, 0, values.Len())
	for i := 1; i < values.Len(); i++ {
		out = append(out, text.Enum(v1.SourceKind(values.Get(i).Number())))
	}
	return out
}

func runSources(ctx context.Context, e *env, args []string) error {
	if _, err := e.parse(e.flags("sources"), args, 0, 0, "sources"); err != nil {
		return err
	}
	resp, err := e.cl.sources.ListSources(ctx, connect.NewRequest(&v1.ListSourcesRequest{}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		var rows [][]string
		for _, st := range resp.Msg.GetSources() {
			s, c := st.GetSource(), st.GetCapabilities()
			var can []string
			for _, f := range []struct {
				ok   bool
				name string
			}{{c.GetBrowse(), "browse"}, {c.GetSearch(), "search"}, {c.GetRevisions(), "revisions"}, {c.GetCard(), "card"}} {
				if f.ok {
					can = append(can, f.name)
				}
			}
			auth := "-"
			switch {
			case len(c.GetCredentials()) > 0 && c.GetTokenPresent():
				auth = "credential kept"
			case len(c.GetCredentials()) > 0:
				auth = "no credential, see nebu credentials"
			case c.GetTokenPresent():
				auth = "token set"
			case c.GetAuthRequired():
				auth = "token needed"
			}
			if auth != "-" && c.GetTokenEnv() != "" {
				auth += " (" + c.GetTokenEnv() + ")"
			}
			var facets, sorts []string
			// A facet that takes no listed value shows the value --filter gives it
			for _, f := range c.GetFacets() {
				id := f.GetId()
				switch f.GetInput() {
				case v1.FacetInput_FACET_INPUT_TOGGLE:
					id += "=true"
				case v1.FacetInput_FACET_INPUT_RANGE:
					id += "=min..max"
				}
				facets = append(facets, id)
			}
			// A ± marks the sorts --asc can flip
			for _, s := range c.GetSorts() {
				id := s.GetId()
				if s.GetReversible() {
					id += "±"
				}
				sorts = append(sorts, id)
			}
			if st.GetError() != "" {
				can = []string{"error: " + st.GetError()}
			}
			rows = append(rows, []string{s.GetId(), s.GetName(), text.Enum(s.GetKind()), origin(s.GetSeeded()), orDash(strings.TrimSpace(c.GetEndpoint() + c.GetWebUrl())), auth, strings.Join(can, ","), strings.Join(sorts, ","), strings.Join(facets, ",")})
		}
		table(w, []string{"ID", "NAME", "PROVIDER", "ORIGIN", "LOCATION", "AUTH", "CAN", "SORTS", "FACETS"}, rows)
	})
}

func origin(seeded bool) string {
	if seeded {
		return "seeded"
	}
	return "added"
}

func sourceRow(w io.Writer, st *v1.SourceStatus) {
	s, c := st.GetSource(), st.GetCapabilities()
	rows := [][]string{
		{"id", s.GetId()},
		{"name", s.GetName()},
		{"provider", c.GetName() + " (" + text.Enum(s.GetKind()) + ")"},
		{"origin", origin(s.GetSeeded())},
		{"transports", strings.Join(c.GetTransports(), ", ")},
		{"created", when(s.GetCreatedAt(), time.RFC3339)},
		{"updated", when(s.GetUpdatedAt(), time.RFC3339)},
	}
	for _, f := range c.GetFields() {
		if f.GetType() == v1.ConfigType_CONFIG_TYPE_SECRET {
			value := "-"
			if slices.Contains(s.GetSecretFieldsSet(), f.GetName()) || s.GetConfig()[f.GetName()] != "" {
				value = "configured"
			}
			rows = append(rows, []string{f.GetName(), value})
			continue
		}
		value, set := s.GetConfig()[f.GetName()]
		if !set {
			value = orDash(f.GetDefault())
			if value != "-" {
				value += " (default)"
			}
		}
		rows = append(rows, []string{f.GetName(), value})
	}
	if st.GetError() != "" {
		rows = append(rows, []string{"error", st.GetError()})
	}
	table(w, nil, rows)
}

func runSourcesProviders(ctx context.Context, e *env, args []string) error {
	if _, err := e.parse(e.flags("sources providers"), args, 0, 0, "sources providers"); err != nil {
		return err
	}
	resp, err := e.cl.sources.ListProviders(ctx, connect.NewRequest(&v1.ListProvidersRequest{}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		var rows [][]string
		for _, p := range resp.Msg.GetProviders() {
			var settings []string
			for _, f := range p.GetFields() {
				s := f.GetName()
				if f.GetRequired() {
					s += "*"
				}
				if f.GetDefault() != "" {
					s += "=" + f.GetDefault()
				}
				if f.GetEnv() != "" {
					s += "=$" + f.GetEnv()
				}
				settings = append(settings, s)
			}
			seeded := "seeded"
			if p.GetConfigured() {
				seeded = "config only"
			}
			rows = append(rows, []string{text.Enum(p.GetKind()), p.GetName(), seeded, strings.Join(p.GetTransports(), ","), strings.Join(settings, " ")})
		}
		table(w, []string{"KIND", "PROVIDER", "DEFAULT", "TRANSPORTS", "SETTINGS"}, rows)
	})
}

func runSourcesAdd(ctx context.Context, e *env, args []string) error {
	fs := e.flags("sources add")
	kind := fs.String("kind", "", "provider, one of "+strings.Join(sourceKinds(), ", "))
	name := fs.String("name", "", "display name, the id when empty")
	var settings multi
	fs.Var(&settings, "set", "setting as name=value, repeatable, see nebu sources providers")
	usage := "sources add <id> --kind KIND [--name NAME] [--set name=value]..."
	positional, err := e.parse(fs, args, 1, 1, usage)
	if err != nil {
		return err
	}
	if *kind == "" {
		return fmt.Errorf("usage: nebu %s", usage)
	}
	k, err := parseSourceKind(*kind)
	if err != nil {
		return err
	}
	cfg, err := pairs(settings, "setting")
	if err != nil {
		return err
	}
	src := &v1.Source{Id: positional[0], Kind: k, Name: *name, Config: cfg}
	resp, err := e.cl.sources.CreateSource(ctx, connect.NewRequest(&v1.CreateSourceRequest{Source: src}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { sourceRow(w, resp.Msg.GetSource()) })
}

func runSourcesUpdate(ctx context.Context, e *env, args []string) error {
	fs := e.flags("sources update")
	name := fs.String("name", "", "display name")
	var settings, unset multi
	fs.Var(&settings, "set", "setting as name=value, repeatable, merged into what the source has")
	fs.Var(&unset, "unset", "setting to drop back to the provider default, repeatable")
	positional, err := e.parse(fs, args, 1, 1, "sources update <id> [--name NAME] [--set name=value]... [--unset name]...")
	if err != nil {
		return err
	}
	cfg, err := pairs(settings, "setting")
	if err != nil {
		return err
	}
	current, err := e.findSource(ctx, positional[0])
	if err != nil {
		return err
	}
	// Updates replace all settings. Merge flag changes into the current settings
	src := current.GetSource()
	if src.Config == nil {
		src.Config = map[string]string{}
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "name" {
			src.Name = *name
		}
	})
	for k, v := range cfg {
		src.Config[k] = v
	}
	for _, k := range unset {
		delete(src.Config, k)
		src.SecretFieldsSet = slices.DeleteFunc(src.SecretFieldsSet, func(name string) bool { return name == k })
	}
	resp, err := e.cl.sources.UpdateSource(ctx, connect.NewRequest(&v1.UpdateSourceRequest{Source: src}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { sourceRow(w, resp.Msg.GetSource()) })
}

func runSourcesRemove(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("sources remove"), args, 1, 1, "sources remove <id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.sources.DeleteSource(ctx, connect.NewRequest(&v1.DeleteSourceRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { fmt.Fprintf(w, "removed %s\n", resp.Msg.GetSource().GetId()) })
}

func runSearch(ctx context.Context, e *env, args []string) error {
	fs := e.flags("search")
	source := fs.String("source", "", "source id, every source when empty")
	kind := fs.String("kind", "", "provider, every source of it merged, one of "+strings.Join(sourceKinds(), ", "))
	limit := fs.Uint("limit", 20, "maximum hits per page")
	sortBy := fs.String("sort", "", "sort id, see nebu sources for what each source accepts")
	asc := fs.Bool("asc", false, "ascending instead of descending")
	author := fs.String("author", "", "only repositories by this owner")
	cursor := fs.String("cursor", "", "continue from the cursor a previous page printed")
	runtimeID := fs.String("runtime", "", "only models a runtime serves, by id, see nebu runtimes")
	var tags, filters, formats multi
	fs.Var(&tags, "tag", "tag filter, repeatable")
	fs.Var(&filters, "filter", "facet filter as facet=value, repeatable: several values comma separated, a range as min..max")
	fs.Var(&formats, "format", "only models held in a format, repeatable: gguf, safetensors, diffusion, nemo, or nemo2")
	query, err := e.parse(fs, args, 0, -1, "search [query words] [flags]")
	if err != nil {
		return err
	}
	req := &v1.SearchRequest{SourceId: *source, Query: strings.Join(query, " "), Tags: tags, Limit: uint32(*limit), Sort: *sortBy, Ascending: *asc, Author: *author, Cursor: *cursor, Filters: map[string]string{}}
	for _, f := range filters {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			return fmt.Errorf("filter %q: expected facet=value", f)
		}
		if prev, dup := req.Filters[k]; dup {
			v = prev + "," + v
		}
		req.Filters[k] = v
	}
	if *runtimeID != "" {
		req.Filters[sources.FacetRuntime] = *runtimeID
	}
	if len(formats) > 0 {
		req.Filters[sources.FacetFormat] = strings.Join(formats, ",")
	}
	names, err := e.runtimeNames(ctx)
	if err != nil {
		return err
	}
	if *kind != "" {
		if req.Kind, err = parseSourceKind(*kind); err != nil {
			return err
		}
	}
	resp, err := e.cl.sources.Search(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		var rows [][]string
		for _, h := range resp.Msg.GetHits() {
			size := "-"
			if h.GetParameters() > 0 {
				size = humanCount(h.GetParameters())
			} else if h.GetSizeBytes() > 0 {
				size = estimate.Human(h.GetSizeBytes())
			}
			rows = append(rows, []string{h.GetSourceId(), h.GetRepo(), h.GetTask(), kindWord(h.GetKind()), size, strconv.FormatUint(h.GetDownloads(), 10), strconv.FormatUint(h.GetLikes(), 10), when(h.GetUpdatedAt(), time.DateOnly), strings.Join(h.GetFormats(), ","), names.of(h.GetRuntimes())})
		}
		table(w, []string{"SOURCE", "REPO", "TASK", "KIND", "SIZE", "DOWNLOADS", "LIKES", "UPDATED", "FORMATS", "RUNS ON"}, rows)
		for _, warn := range resp.Msg.GetWarnings() {
			fmt.Fprintln(w, "warning:", warn)
		}
		var notes []string
		if resp.Msg.GetTotal() > 0 {
			notes = append(notes, fmt.Sprintf("%d matches", resp.Msg.GetTotal()))
		}
		if resp.Msg.GetNextCursor() != "" {
			notes = append(notes, fmt.Sprintf("next page: --cursor %q", resp.Msg.GetNextCursor()))
		}
		if len(notes) > 0 {
			fmt.Fprintln(w, "\n"+strings.Join(notes, ", "))
		}
	})
}

// Short model kind, or empty if unknown
func kindWord(k v1.ModelKind) string {
	if k == v1.ModelKind_MODEL_KIND_UNSPECIFIED {
		return "-"
	}
	return text.Enum(k)
}

// Runtime bitmask positions, cached from the daemon
type runtimeNames map[uint32]string

func (e *env) runtimeNames(ctx context.Context) (runtimeNames, error) {
	resp, err := e.cl.runtimes.ListRuntimes(ctx, connect.NewRequest(&v1.ListRuntimesRequest{}))
	if err != nil {
		return nil, err
	}
	out := runtimeNames{}
	for _, rt := range resp.Msg.GetRuntimes() {
		out[rt.GetRuntime().GetBit()] = rt.GetRuntime().GetId()
	}
	return out, nil
}

// Comma-separated runtime names, or a dash for none
func (n runtimeNames) of(mask uint32) string {
	var out []string
	for bit := uint32(1); bit != 0 && bit <= mask; bit <<= 1 {
		if mask&bit != 0 {
			if id, ok := n[bit]; ok {
				out = append(out, id)
			}
		}
	}
	return orDash(strings.Join(out, ","))
}

func runRevisions(ctx context.Context, e *env, args []string) error {
	fs := e.flags("revisions")
	source := fs.String("source", "", "source id (default: first configured)")
	positional, err := e.parse(fs, args, 1, 1, "revisions <repo> [--source S]")
	if err != nil {
		return err
	}
	resp, err := e.cl.sources.ListRevisions(ctx, connect.NewRequest(&v1.ListRevisionsRequest{SourceId: *source, Repo: positional[0]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		var rows [][]string
		for _, r := range resp.Msg.GetRevisions() {
			def, size := "", "-"
			if r.GetDefault() {
				def = "*"
			}
			if r.GetSizeBytes() > 0 {
				size = estimate.Human(r.GetSizeBytes())
			}
			rows = append(rows, []string{def, r.GetName(), r.GetRepo(), shortCommit(r.GetCommit()), size, when(r.GetUpdatedAt(), time.DateOnly), r.GetDetail()})
		}
		table(w, []string{"", "REVISION", "REPO", "COMMIT", "SIZE", "UPDATED", "DETAIL"}, rows)
	})
}

func runCard(ctx context.Context, e *env, args []string) error {
	fs := e.flags("card")
	source := fs.String("source", "", "source id (default: first configured)")
	positional, err := e.parse(fs, args, 1, 1, "card <repo>[@revision] [--source S]")
	if err != nil {
		return err
	}
	repo, revision := splitRef(positional[0])
	resp, err := e.cl.sources.GetModelCard(ctx, connect.NewRequest(&v1.GetModelCardRequest{SourceId: *source, Repo: repo, Revision: revision}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		card := resp.Msg.GetCard()
		switch {
		case card.GetMarkdown() != "":
			fmt.Fprintln(w, card.GetMarkdown())
		case card.GetHtml() != "":
			fmt.Fprintln(w, sources.StripTags(card.GetHtml()))
		default:
			fmt.Fprintln(w, "no card published")
		}
		if card.GetUrl() != "" {
			fmt.Fprintln(w, "\n"+card.GetUrl())
		}
	})
}

func runInspect(ctx context.Context, e *env, args []string) error {
	fs := e.flags("inspect")
	source := fs.String("source", "", "source id (default: first configured)")
	slot := fs.String("slot", "", "slot ID or name. Plan using its devices, memory budget and settings.")
	meshFit := fs.Bool("mesh", false, "the fit table across the mesh: every shape and node set for the stored groups")
	span := fs.String("span", "", "with --mesh, the nodes the plan may use, comma separated")
	shape := fs.String("shape", "", "with --mesh, one shape instead of every shape")
	profile := fs.String("profile", "", "planning profile with --mesh: chat, agent, batch or auto")
	var runtimes, groups, contexts, params multi
	fs.Var(&runtimes, "runtime", "runtime id, repeatable")
	fs.Var(&groups, "group", "weight group name, repeatable")
	fs.Var(&contexts, "ctx", "context length, repeatable")
	fs.Var(&params, "param", "runtime parameter as name=value. Repeatable. Overrides the slot setting.")
	positional, err := e.parse(fs, args, 1, 1, "inspect <repo>[@revision] [flags]")
	if err != nil {
		return err
	}
	repo, revision := splitRef(positional[0])
	paramMap, err := pairs(params, "param")
	if err != nil {
		return err
	}
	if *meshFit {
		shapeValue, err := parseShape(*shape)
		if err != nil {
			return err
		}
		profileValue, err := parseProfile(*profile)
		if err != nil {
			return err
		}
		runtimeID := ""
		if len(runtimes) > 0 {
			runtimeID = runtimes[0]
		}
		return e.inspectMesh(ctx, *source, repo, groups, runtimeID, paramMap, parseSpan(*span), shapeValue, profileValue)
	}
	req := &v1.InspectRequest{SourceId: *source, Repo: repo, Revision: revision, Groups: groups, RuntimeIds: runtimes, Params: paramMap, SlotId: *slot}
	for _, c := range contexts {
		n, err := strconv.ParseUint(c, 10, 32)
		if err != nil {
			return fmt.Errorf("ctx %q: %w", c, err)
		}
		req.Contexts = append(req.Contexts, uint32(n))
	}
	resp, err := e.cl.estimate.Inspect(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		m := resp.Msg.GetModel()
		fmt.Fprintf(w, "%s@%s %s\n", m.GetRepo(), m.GetRevision(), m.GetCommit())
		section(w, "weight groups")
		var rows [][]string
		for _, d := range resp.Msg.GetDescriptors() {
			p := d.GetParams()
			rows = append(rows, []string{d.GetGroup(), d.GetFormatId(), d.GetArchitecture(), humanCount(d.GetParameterCount()), fmt.Sprintf("%.2f", d.GetBitsPerWeight()), estimate.Human(d.GetTotalBytes()), num(p["n_layer"]), num(p["n_ctx_train"]), num(p["n_expert"])})
		}
		table(w, []string{"GROUP", "FORMAT", "ARCH", "PARAMS", "BPW", "WEIGHTS", "LAYERS", "CTX TRAIN", "EXPERTS"}, rows)
		section(w, "fit")
		rows = nil
		for _, r := range resp.Msg.GetRows() {
			plan := r.GetPlan()
			rows = append(rows, []string{r.GetGroup(), r.GetRuntimeId(), fitContext(r), loud(plan.GetVerdict()), loud(r.GetFree().GetVerdict()), poolUsage(plan, v1.PoolKind_POOL_KIND_DEVICE), poolUsage(plan, v1.PoolKind_POOL_KIND_HOST), estimate.Human(plan.GetCacheBytes()), planComputeText(plan), placements(plan), plan.GetDetail()})
		}
		table(w, []string{"GROUP", "RUNTIME", "CTX", "TOTAL", "FREE NOW", "DEVICE", "HOST", "CACHE", "COMPUTE", "PLACEMENT", "DETAIL"}, rows)
		var draftRows [][]string
		for _, a := range m.GetArtifacts() {
			if a.GetRole() == v1.ArtifactRole_ARTIFACT_ROLE_DRAFT {
				draftRows = append(draftRows, []string{orDash(a.GetGroup()), a.GetPath(), estimate.Human(a.GetSizeBytes())})
			}
		}
		if len(draftRows) > 0 {
			section(w, "optional draft parts")
			table(w, []string{"GROUP", "PATH", "SIZE"}, draftRows)
		}
		for _, warn := range resp.Msg.GetWarnings() {
			fmt.Fprintln(w, "warning:", warn)
		}
	})
}

// Formats context length, marking rows solved by the planner
func fitContext(r *v1.FitRow) string {
	if r.GetContext() != 0 {
		return strconv.FormatUint(uint64(r.GetContext()), 10)
	}
	return "auto " + r.GetPlan().GetParams()["n_ctx"]
}

func num(f float64) string {
	if f == 0 {
		return "-"
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func poolUsage(plan *v1.MemoryPlan, kind v1.PoolKind) string {
	var used, capacity uint64
	for _, p := range plan.GetPools() {
		if p.GetKind() == kind || (kind == v1.PoolKind_POOL_KIND_DEVICE && p.GetKind() == v1.PoolKind_POOL_KIND_UNIFIED) {
			used += p.GetUsedBytes()
			capacity += p.GetCapacityBytes()
		}
	}
	if capacity == 0 {
		return "-"
	}
	return fmt.Sprintf("%s/%s", estimate.Human(used), estimate.Human(capacity))
}

func placements(plan *v1.MemoryPlan) string {
	type tally struct{ device, host uint32 }
	counts := map[v1.TensorGroupKind]*tally{}
	var order []v1.TensorGroupKind
	for _, p := range plan.GetPlacements() {
		t, ok := counts[p.GetKind()]
		if !ok {
			t = &tally{}
			counts[p.GetKind()] = t
			order = append(order, p.GetKind())
		}
		if p.GetPoolId() == text.Enum(v1.PoolKind_POOL_KIND_HOST) {
			t.host += p.GetCount()
		} else {
			t.device += p.GetCount()
		}
	}
	var parts []string
	for _, k := range order {
		t := counts[k]
		if t.device == 0 {
			parts = append(parts, text.Enum(k)+":host")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %d/%d", text.Enum(k), t.device, t.device+t.host))
	}
	for _, p := range plan.GetSkipped() {
		parts = append(parts, text.Enum(p.GetKind())+":disk")
	}
	return strings.Join(parts, " ")
}

// Summarizes a plan
func planLine(plan *v1.MemoryPlan) string {
	compute := ""
	if plan.GetComputeBytes() > 0 {
		compute = " compute " + estimate.Human(plan.GetComputeBytes())
	}
	return fmt.Sprintf("%s device %s host %s cache %s%s reserve %s %s %s", loud(plan.GetVerdict()), poolUsage(plan, v1.PoolKind_POOL_KIND_DEVICE), poolUsage(plan, v1.PoolKind_POOL_KIND_HOST), estimate.Human(plan.GetCacheBytes()), compute, estimate.Human(plan.GetReserveBytes()), placements(plan), plan.GetDetail())
}

func planComputeText(plan *v1.MemoryPlan) string {
	if plan.GetComputeBytes() == 0 {
		return "-"
	}
	return estimate.Human(plan.GetComputeBytes())
}

func devicePCIeText(d *v1.Device) string {
	f := d.GetFacts()
	cur := formatPCIeLink(strings.TrimSpace(f["pcie_gen"]), strings.TrimSpace(f["pcie_width"]))
	maxLink := formatPCIeLink(strings.TrimSpace(f["pcie_max_gen"]), strings.TrimSpace(f["pcie_max_width"]))
	peakLink := formatPCIeLink(strings.TrimSpace(f["pcie_peak_gen"]), strings.TrimSpace(f["pcie_peak_width"]))
	pstate := strings.TrimSpace(f["pstate"])
	util := strings.TrimSpace(f["gpu_util_pct"])

	if cur == "" && maxLink == "" {
		return "-"
	}
	base := cur
	if base == "" {
		base = "max " + maxLink
	}
	var notes []string
	if cur != "" && maxLink != "" && cur != maxLink {
		notes = append(notes, "max "+maxLink)
	}
	if peakLink != "" && peakLink != cur {
		notes = append(notes, "peak "+peakLink)
	}
	if pstate != "" {
		notes = append(notes, pstate)
	}
	if util != "" {
		notes = append(notes, util+"%")
	}
	if len(notes) > 0 {
		return fmt.Sprintf("%s (%s)", base, strings.Join(notes, ", "))
	}
	return base
}

func formatUint32List(vals []uint32) string {
	if len(vals) == 0 {
		return "-"
	}
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = strconv.FormatUint(uint64(v), 10)
	}
	return strings.Join(parts, ",")
}

func formatPeerLinks(links map[string]string) string {
	if len(links) == 0 {
		return ""
	}
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(links)) {
		parts = append(parts, k+"="+links[k])
	}
	return strings.Join(parts, ", ")
}

func formatPCIeLink(gen, width string) string {
	switch {
	case gen != "" && width != "":
		return "Gen" + gen + " x" + width
	case gen != "":
		return "Gen" + gen
	case width != "":
		return "x" + width
	default:
		return ""
	}
}

func cacheDomainSummary(domains []*v1.CacheDomain) string {
	if len(domains) == 0 {
		return "-"
	}
	var size uint64
	uniform := true
	for i, d := range domains {
		if i == 0 {
			size = d.GetSizeBytes()
		} else if d.GetSizeBytes() != size {
			uniform = false
		}
	}
	if uniform && size > 0 {
		return fmt.Sprintf("%d x %s", len(domains), estimate.Human(size))
	}
	return strconv.Itoa(len(domains))
}
