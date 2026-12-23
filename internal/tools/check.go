package tools

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/lotekrelay/nebu/internal/db"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Returned when a tool server's settings are malformed
var ErrServer = errors.New("invalid tool server")

var serverName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)

// CheckServer trims and validates one tool server's kind-specific settings.
// When requireName is false, an empty name is allowed (used when probing an unsaved draft).
func CheckServer(s *v1.ToolServer, requireName bool) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrServer}, args...)...)
	}
	if s == nil {
		return bad("tool server is empty")
	}
	s.Name = strings.TrimSpace(s.GetName())
	if requireName {
		if s.GetName() == "" {
			return bad("tool server needs a name")
		}
		if !serverName.MatchString(s.GetName()) || strings.Contains(s.GetName(), Join) {
			return bad("the name %q is not letters, digits, - and _, at most 32, without two underscores in a row", s.GetName())
		}
	}
	label := s.GetName()
	if label == "" {
		label = "tool server"
	}
	s.AllowedTools = dedupTrimAll(s.GetAllowedTools())
	s.Provider, s.SearxngUrl, s.BraveKey = strings.TrimSpace(s.GetProvider()), strings.TrimRight(strings.TrimSpace(s.GetSearxngUrl()), "/"), strings.TrimSpace(s.GetBraveKey())
	s.Command, s.Url = strings.TrimSpace(s.GetCommand()), strings.TrimSpace(s.GetUrl())
	s.Args = trimAll(s.GetArgs())
	if len(s.GetEnv()) > 0 {
		cleaned := make(map[string]string, len(s.GetEnv()))
		for k, v := range s.GetEnv() {
			k = strings.TrimSpace(k)
			if k == "" || strings.ContainsAny(k, "= \t\r\n") {
				return bad("%s: environment variable names cannot be empty or contain = or whitespace", label)
			}
			cleaned[k] = v
		}
		s.Env = cleaned
	}
	if len(s.GetHeaders()) > 0 {
		cleaned := make(map[string]string, len(s.GetHeaders()))
		for k, v := range s.GetHeaders() {
			k = strings.TrimSpace(k)
			if k == "" || strings.ContainsAny(k, ": \t\r\n") {
				return bad("%s: HTTP header names cannot be empty or contain colons or whitespace", label)
			}
			if strings.ContainsAny(v, "\r\n") {
				return bad("%s: HTTP header values cannot contain line breaks", label)
			}
			cleaned[k] = strings.TrimSpace(v)
		}
		s.Headers = cleaned
	}
	switch s.GetKind() {
	case v1.ToolServerKind_TOOL_SERVER_KIND_SEARCH:
		switch s.GetProvider() {
		case "searxng":
			u, err := url.Parse(s.GetSearxngUrl())
			if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
				return bad("%s: the SearXNG URL must start with http:// or https:// and name a host", label)
			}
		case "brave":
			if s.GetBraveKey() == "" {
				return bad("%s: Brave Search needs a subscription token", label)
			}
		default:
			return bad("%s: web search provider %q is not searxng or brave", label, s.GetProvider())
		}
	case v1.ToolServerKind_TOOL_SERVER_KIND_FETCH:
	case v1.ToolServerKind_TOOL_SERVER_KIND_STDIO:
		if s.GetCommand() == "" {
			return bad("%s: a stdio server needs a command", label)
		}
	case v1.ToolServerKind_TOOL_SERVER_KIND_HTTP:
		u, err := url.Parse(s.GetUrl())
		if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			return bad("%s: the URL must start with http:// or https:// and name a host", label)
		}
	default:
		return bad("%s: the kind must be search, fetch, stdio, or http", label)
	}
	return nil
}

// Trims and checks tool servers, assigning ids and refusing clashes and missing settings
func Check(list []*v1.ToolServer) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrServer}, args...)...)
	}
	names := map[string]bool{}
	ids := map[string]bool{}
	offered := map[string]string{}
	for i, s := range list {
		if s == nil {
			return bad("tool server %d is empty", i+1)
		}
		s.Name = strings.TrimSpace(s.GetName())
		if s.GetName() == "" {
			return bad("tool server %d needs a name", i+1)
		}
		if err := CheckServer(s, true); err != nil {
			return err
		}
		if names[s.GetName()] {
			return bad("two tool servers are named %s", s.GetName())
		}
		names[s.GetName()] = true
		if s.GetId() == "" {
			s.Id = db.NewID()
		}
		if ids[s.GetId()] {
			return bad("two tool servers share the id %s", s.GetId())
		}
		ids[s.GetId()] = true
		switch s.GetKind() {
		case v1.ToolServerKind_TOOL_SERVER_KIND_SEARCH:
			if err := claim(offered, SearchTool, s); err != nil {
				return bad("%v", err)
			}
		case v1.ToolServerKind_TOOL_SERVER_KIND_FETCH:
			if err := claim(offered, FetchTool, s); err != nil {
				return bad("%v", err)
			}
		}
	}
	return nil
}

// Records which enabled server offers a fixed tool name, refusing a second
func claim(offered map[string]string, tool string, s *v1.ToolServer) error {
	if !s.GetEnabled() {
		return nil
	}
	if other, taken := offered[tool]; taken {
		return fmt.Errorf("%s and %s would both offer %s, turn one off", other, s.GetName(), tool)
	}
	offered[tool] = s.GetName()
	return nil
}

func trimAll(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func dedupTrimAll(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
