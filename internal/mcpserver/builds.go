package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

type stepIn struct {
	Name    string            `json:"name,omitempty" jsonschema:"Step name shown in logs"`
	Command []string          `json:"command,omitempty" jsonschema:"Command and arguments, executed without a shell"`
	Script  string            `json:"script,omitempty" jsonschema:"Shell script executed by sh instead of command"`
	Env     map[string]string `json:"env,omitempty" jsonschema:"environment variables for this step"`
	Dir     string            `json:"dir,omitempty" jsonschema:"working directory relative to the source tree"`
}

type patchIn struct {
	ID      string `json:"id,omitempty"`
	URL     string `json:"url,omitempty" jsonschema:"URL of the unified diff"`
	Content string `json:"content,omitempty" jsonschema:"Inline unified diff instead of url"`
	Strip   uint32 `json:"strip,omitempty" jsonschema:"leading path components stripped from the diff's paths (default 1)"`
}

type buildIn struct {
	RuntimeID      string            `json:"runtime_id" jsonschema:"runtime to build, such as llamacpp"`
	RecipeID       string            `json:"recipe_id,omitempty" jsonschema:"Build recipe. Empty uses the runtime default."`
	Variant        string            `json:"variant,omitempty" jsonschema:"Backend to build. Empty selects the first supported by this host."`
	Ref            string            `json:"ref,omitempty" jsonschema:"Tag, branch, commit, or ref such as refs/pull/123/head. Empty uses the newest release."`
	Repo           string            `json:"repo,omitempty" jsonschema:"Repository overriding the recipe source. Accepts a URL or GitHub owner/name."`
	Vars           map[string]string `json:"vars,omitempty" jsonschema:"recipe variables by name"`
	SkipPatches    []string          `json:"skip_patches,omitempty" jsonschema:"recipe patches to leave out, by id"`
	Patches        []patchIn         `json:"patches,omitempty" jsonschema:"diffs applied to the source after the recipe's patches"`
	Steps          []stepIn          `json:"steps,omitempty" jsonschema:"steps to run in place of the recipe's"`
	Env            map[string]string `json:"env,omitempty" jsonschema:"environment variables for every step"`
	Outputs        []string          `json:"outputs,omitempty" jsonschema:"Output paths in the source tree. Supports globs. Overrides recipe output paths."`
	Binary         string            `json:"binary,omitempty" jsonschema:"Server binary path within the build output, overriding the recipe default"`
	Sandbox        string            `json:"sandbox,omitempty" jsonschema:"Build environment: host uses local tools, oci uses a container"`
	Image          string            `json:"image,omitempty" jsonschema:"container image for the oci sandbox"`
	TimeoutMinutes uint32            `json:"timeout_minutes,omitempty" jsonschema:"Maximum build duration. Omit to use the recipe timeout."`
	Force          bool              `json:"force,omitempty" jsonschema:"build again when this exact build already exists"`
}

// The sandbox a name stands for, the configured one when empty
func sandboxOf(name string) (v1.SandboxKind, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "":
		return v1.SandboxKind_SANDBOX_KIND_UNSPECIFIED, nil
	case "host":
		return v1.SandboxKind_SANDBOX_KIND_HOST, nil
	case "oci", "container":
		return v1.SandboxKind_SANDBOX_KIND_OCI, nil
	}
	return 0, fmt.Errorf("sandbox must be host or oci, not %q", name)
}

// The build request a tool call describes
func (in buildIn) request() (*v1.BuildRequest, error) {
	sandbox, err := sandboxOf(in.Sandbox)
	if err != nil {
		return nil, err
	}
	req := &v1.BuildRequest{
		RuntimeId: in.RuntimeID, RecipeId: in.RecipeID, Variant: in.Variant, Ref: in.Ref, Repo: in.Repo, Vars: in.Vars, SkipPatches: in.SkipPatches,
		Env: in.Env, Outputs: in.Outputs, Binary: in.Binary, Sandbox: sandbox, Image: in.Image, TimeoutMs: in.TimeoutMinutes * 60_000, Force: in.Force,
	}
	for _, s := range in.Steps {
		req.Steps = append(req.Steps, &v1.BuildStep{Name: s.Name, Command: s.Command, Script: s.Script, Env: s.Env, Dir: s.Dir})
	}
	for _, p := range in.Patches {
		req.Patches = append(req.Patches, &v1.Patch{Id: p.ID, Url: p.URL, Content: p.Content, Strip: p.Strip})
	}
	return req, nil
}

// What the build tools say of the parts of a build a call may set
const buildParts = "Use ref to select a tag, branch, commit, or ref such as refs/pull/123/head, and repo to select a different repository. Override recipe variables with vars, add patches with patches, and set environment variables with env. Replace build commands with steps and choose retained files with outputs and binary. Step command, script, and env values support templates. {{.Src}} is the source directory, {{.Out}} is the output directory, and {{.Root}} is the build directory. {{.Jobs}} is the parallel job count. {{.Ref}}, {{.Commit}}, and {{.Variant}} identify the build target. {{.Vars.name}} reads a recipe variable."

// Adds the tools listing recipes, previewing and starting builds, and removing builds and installs
func (n *nebu) addBuildTools(s *mcp.Server, ro *mcp.ToolAnnotations) {
	gone := &mcp.ToolAnnotations{DestructiveHint: ptr(true)}
	mcp.AddTool(s, &mcp.Tool{Name: "list_recipes", Description: "Lists runtime build recipes with variants, variables, patches and missing host dependencies", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in runtimeIn) (*mcp.CallToolResult, any, error) {
		r, err := n.builds.ListRecipes(ctx, connect.NewRequest(&v1.ListRecipesRequest{RuntimeId: in.RuntimeID}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "preview_build", Description: "Previews a build without running it. Returns the resolved commit, steps, output files and any matching existing build. Returned steps can be passed to build_runtime.", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in buildIn) (*mcp.CallToolResult, any, error) {
		build, err := in.request()
		if err != nil {
			return nil, nil, err
		}
		req, err := checked(&v1.PreviewBuildRequest{Build: build})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.builds.PreviewBuild(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "build_runtime", Description: "Builds a runtime from source, installs what it built, and returns the build and its task. " + buildParts}, func(ctx context.Context, _ *mcp.CallToolRequest, in buildIn) (*mcp.CallToolResult, any, error) {
		build, err := in.request()
		if err != nil {
			return nil, nil, err
		}
		req, err := checked(build)
		if err != nil {
			return nil, nil, err
		}
		r, err := n.builds.Build(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "list_builds", Description: "Lists builds newest first with their states, refs, commits, errors, and the requests they were made from", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in runtimeIn) (*mcp.CallToolResult, any, error) {
		r, err := n.builds.ListBuilds(ctx, connect.NewRequest(&v1.ListBuildsRequest{RuntimeId: in.RuntimeID}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "get_build", Description: "Returns a build with its directory, task, installation and original request. Build logs are available through the task.", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
		r, err := n.builds.GetBuild(ctx, connect.NewRequest(&v1.GetBuildRequest{Id: in.ID}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "remove_build", Description: "Removes a build, its tree, and the install it made", Annotations: gone}, func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
		r, err := n.builds.RemoveBuild(ctx, connect.NewRequest(&v1.RemoveBuildRequest{Id: in.ID}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "remove_install", Description: "Removes an installed runtime and its downloaded or built files. Fails if a slot or instance is using it.", Annotations: gone}, func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
		r, err := n.runtimes.RemoveInstall(ctx, connect.NewRequest(&v1.RemoveInstallRequest{Id: in.ID}))
		return n.as(false)(msgOf(r, err))
	})
}
