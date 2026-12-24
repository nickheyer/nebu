package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"connectrpc.com/connect"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func customCommands() command {
	return command{
		name:    "custom",
		summary: "manage declarative black-box custom runtimes, files, and route invocation",
		run:     runCustomList,
		local:   true,
		sub: []command{
			{name: "list", summary: "list custom runtimes and watch directories", run: runCustomList, local: true},
			{name: "show", summary: "show one custom runtime spec and bundle files", run: runCustomShow, local: true},
			{name: "apply", summary: "create or update a custom runtime from a YAML file", run: runCustomApply, local: true},
			{name: "delete", summary: "delete a writable custom runtime", run: runCustomDelete, local: true},
			{name: "preview", summary: "validate and dry-run render a custom runtime YAML file", run: runCustomPreview, local: true},
			{name: "files", summary: "list, read, put, or delete bundle or slot workspace files", run: runCustomFiles, local: true},
			{name: "invoke", summary: "call an arbitrary HTTP endpoint on any route", run: runCustomInvoke},
		},
	}
}

func runCustomList(ctx context.Context, e *env, args []string) error {
	fs := e.flags("custom list")
	query := fs.String("query", "", "filter by id, name, description, or path")
	if _, err := e.parse(fs, args, 0, 0, "custom list [--query TEXT]"); err != nil {
		return err
	}
	resp, err := e.cl.custom.ListCustomRuntimes(ctx, connect.NewRequest(&v1.ListCustomRuntimesRequest{Query: *query}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "custom_dir: %s\n", resp.Msg.GetCustomDir())
		if len(resp.Msg.GetWatchDirs()) > 0 {
			fmt.Fprintf(w, "watch_dirs: %s\n", strings.Join(resp.Msg.GetWatchDirs(), ", "))
		}
		fmt.Fprintln(w)
		var rows [][]string
		for _, cr := range resp.Msg.GetRuntimes() {
			status := "valid"
			if !cr.GetValid() {
				status = "invalid: " + cr.GetError()
			}
			mode := "rw"
			if cr.GetReadOnly() {
				mode = "ro"
			}
			rows = append(rows, []string{cr.GetId(), cr.GetSpec().GetName(), mode, status, cr.GetSpecPath()})
		}
		if len(rows) == 0 {
			fmt.Fprintln(w, "no custom runtimes configured (drop <id>/runtime.yaml into custom_dir or run nebu custom apply)")
			return
		}
		table(w, []string{"ID", "NAME", "MODE", "STATUS", "PATH"}, rows)
	})
}

func runCustomShow(ctx context.Context, e *env, args []string) error {
	fs := e.flags("custom show")
	positional, err := e.parse(fs, args, 1, 1, "custom show <id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.custom.GetCustomRuntime(ctx, connect.NewRequest(&v1.GetCustomRuntimeRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		cr := resp.Msg.GetRuntime()
		fmt.Fprintf(w, "id:         %s\n", cr.GetId())
		fmt.Fprintf(w, "valid:      %v\n", cr.GetValid())
		if cr.GetError() != "" {
			fmt.Fprintf(w, "error:      %s\n", cr.GetError())
		}
		fmt.Fprintf(w, "spec_path:  %s\n", cr.GetSpecPath())
		fmt.Fprintf(w, "bundle_dir: %s\n", cr.GetBundleDir())
		if len(cr.GetFiles()) > 0 {
			fmt.Fprintln(w, "\nfiles:")
			for _, f := range cr.GetFiles() {
				fmt.Fprintf(w, "  %s (%d B)\n", f.GetPath(), f.GetSizeBytes())
			}
		}
		fmt.Fprintf(w, "\n%s", cr.GetRawYaml())
		if !strings.HasSuffix(cr.GetRawYaml(), "\n") {
			fmt.Fprintln(w)
		}
	})
}

func runCustomApply(ctx context.Context, e *env, args []string) error {
	fs := e.flags("custom apply")
	id := fs.String("id", "", "override runtime id")
	positional, err := e.parse(fs, args, 1, 1, "custom apply <runtime.yaml | -> [--id ID]")
	if err != nil {
		return err
	}
	var raw []byte
	if positional[0] == "-" {
		raw, err = io.ReadAll(os.Stdin)
	} else {
		raw, err = os.ReadFile(positional[0])
	}
	if err != nil {
		return err
	}
	resp, err := e.cl.custom.PutCustomRuntime(ctx, connect.NewRequest(&v1.PutCustomRuntimeRequest{
		Id:      *id,
		RawYaml: string(raw),
	}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		cr := resp.Msg.GetRuntime()
		fmt.Fprintf(w, "applied custom runtime %s at %s\n", cr.GetId(), cr.GetSpecPath())
	})
}

func runCustomDelete(ctx context.Context, e *env, args []string) error {
	fs := e.flags("custom delete")
	force := fs.Bool("force", false, "delete even if referenced by a slot or running instance")
	positional, err := e.parse(fs, args, 1, 1, "custom delete <id> [--force]")
	if err != nil {
		return err
	}
	resp, err := e.cl.custom.DeleteCustomRuntime(ctx, connect.NewRequest(&v1.DeleteCustomRuntimeRequest{
		Id:    positional[0],
		Force: *force,
	}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "deleted custom runtime %s\n", resp.Msg.GetRuntime().GetId())
	})
}

func runCustomPreview(ctx context.Context, e *env, args []string) error {
	fs := e.flags("custom preview")
	slotName := fs.String("name", "", "sample slot or route name")
	var params multi
	fs.Var(&params, "param", "sample param as name=value")
	extraArgs := fs.String("args", "", "sample extra command arguments")
	positional, err := e.parse(fs, args, 1, 1, "custom preview <runtime.yaml> [--name NAME] [--param k=v]... [--args TEXT]")
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(positional[0])
	if err != nil {
		return err
	}
	pm, err := pairs(params, "param")
	if err != nil {
		return err
	}
	resp, err := e.cl.custom.PreviewCustomRuntime(ctx, connect.NewRequest(&v1.PreviewCustomRuntimeRequest{
		RawYaml:  string(raw),
		SlotName: *slotName,
		Params:   pm,
		Args:     *extraArgs,
	}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "valid: %v\n", resp.Msg.GetValid())
		for _, er := range resp.Msg.GetErrors() {
			fmt.Fprintf(w, "error: %s\n", er)
		}
		for _, warn := range resp.Msg.GetWarnings() {
			fmt.Fprintf(w, "warning: %s\n", warn)
		}
		if len(resp.Msg.GetPrepareCommand()) > 0 {
			fmt.Fprintf(w, "prepare: %s\n", strings.Join(resp.Msg.GetPrepareCommand(), " "))
		}
		if len(resp.Msg.GetCommand()) > 0 {
			fmt.Fprintf(w, "command: %s\n", strings.Join(resp.Msg.GetCommand(), " "))
		}
	})
}

func runCustomFiles(ctx context.Context, e *env, args []string) error {
	fs := e.flags("custom files")
	runtimeID := fs.String("runtime", "", "custom runtime id (bundle files)")
	slotID := fs.String("slot", "", "slot id or name (persistent workspace files)")
	putPath := fs.String("put", "", "destination relative path to upload")
	fromFile := fs.String("from", "", "local file path to upload with --put")
	execBit := fs.Bool("executable", false, "mark uploaded file executable")
	readPath := fs.String("read", "", "relative path to print")
	delPath := fs.String("delete", "", "relative path to delete")
	if _, err := e.parse(fs, args, 0, 0, "custom files (--runtime ID | --slot ID) [--read PATH | --put PATH --from FILE | --delete PATH]"); err != nil {
		return err
	}
	if (*runtimeID == "") == (*slotID == "") {
		return fmt.Errorf("specify exactly one of --runtime or --slot")
	}
	if *putPath != "" {
		if *fromFile == "" {
			return fmt.Errorf("--put requires --from <local-file>")
		}
		data, err := os.ReadFile(*fromFile)
		if err != nil {
			return err
		}
		if *runtimeID != "" {
			resp, err := e.cl.custom.PutRuntimeFile(ctx, connect.NewRequest(&v1.PutRuntimeFileRequest{
				RuntimeId: *runtimeID, Path: *putPath, Content: data, Executable: *execBit,
			}))
			if err != nil {
				return err
			}
			return e.print(resp.Msg, func(w io.Writer) { fmt.Fprintf(w, "wrote %s (%d B)\n", resp.Msg.GetFile().GetPath(), resp.Msg.GetFile().GetSizeBytes()) })
		}
		resp, err := e.cl.custom.PutSlotFile(ctx, connect.NewRequest(&v1.PutSlotFileRequest{
			SlotId: *slotID, Path: *putPath, Content: data, Executable: *execBit,
		}))
		if err != nil {
			return err
		}
		return e.print(resp.Msg, func(w io.Writer) { fmt.Fprintf(w, "wrote %s (%d B)\n", resp.Msg.GetFile().GetPath(), resp.Msg.GetFile().GetSizeBytes()) })
	}
	if *readPath != "" {
		if *runtimeID != "" {
			resp, err := e.cl.custom.ReadRuntimeFile(ctx, connect.NewRequest(&v1.ReadRuntimeFileRequest{RuntimeId: *runtimeID, Path: *readPath}))
			if err != nil {
				return err
			}
			return e.print(resp.Msg, func(w io.Writer) { _, _ = w.Write(resp.Msg.GetContent()) })
		}
		resp, err := e.cl.custom.ReadSlotFile(ctx, connect.NewRequest(&v1.ReadSlotFileRequest{SlotId: *slotID, Path: *readPath}))
		if err != nil {
			return err
		}
		return e.print(resp.Msg, func(w io.Writer) { _, _ = w.Write(resp.Msg.GetContent()) })
	}
	if *delPath != "" {
		if *runtimeID != "" {
			resp, err := e.cl.custom.DeleteRuntimeFile(ctx, connect.NewRequest(&v1.DeleteRuntimeFileRequest{RuntimeId: *runtimeID, Path: *delPath}))
			if err != nil {
				return err
			}
			return e.print(resp.Msg, func(w io.Writer) { fmt.Fprintf(w, "deleted %s\n", resp.Msg.GetPath()) })
		}
		resp, err := e.cl.custom.DeleteSlotFile(ctx, connect.NewRequest(&v1.DeleteSlotFileRequest{SlotId: *slotID, Path: *delPath}))
		if err != nil {
			return err
		}
		return e.print(resp.Msg, func(w io.Writer) { fmt.Fprintf(w, "deleted %s\n", resp.Msg.GetPath()) })
	}
	if *runtimeID != "" {
		resp, err := e.cl.custom.ListRuntimeFiles(ctx, connect.NewRequest(&v1.ListRuntimeFilesRequest{RuntimeId: *runtimeID}))
		if err != nil {
			return err
		}
		return e.print(resp.Msg, func(w io.Writer) {
			fmt.Fprintf(w, "root: %s\n", resp.Msg.GetRoot())
			for _, f := range resp.Msg.GetFiles() {
				fmt.Fprintf(w, "%s\t%d B\n", f.GetPath(), f.GetSizeBytes())
			}
		})
	}
	resp, err := e.cl.custom.ListSlotFiles(ctx, connect.NewRequest(&v1.ListSlotFilesRequest{SlotId: *slotID}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "root: %s\n", resp.Msg.GetRoot())
		for _, f := range resp.Msg.GetFiles() {
			fmt.Fprintf(w, "%s\t%d B\n", f.GetPath(), f.GetSizeBytes())
		}
	})
}

func runCustomInvoke(ctx context.Context, e *env, args []string) error {
	fs := e.flags("custom invoke")
	port := fs.String("port", "", "named port on multi-port custom runtime")
	method := fs.String("method", "POST", "HTTP method")
	reqPath := fs.String("path", "/", "request path")
	query := fs.String("query", "", "query string")
	body := fs.String("body", "", "request body string")
	var headers multi
	fs.Var(&headers, "header", "HTTP header as Key=Value (repeatable)")
	timeout := fs.Uint("timeout", 60, "timeout in seconds")
	positional, err := e.parse(fs, args, 1, 1, "custom invoke <route> [--method POST] [--path /] [--body JSON] [--header K=V]")
	if err != nil {
		return err
	}
	hdrMap, err := pairs(headers, "header")
	if err != nil {
		return err
	}
	resp, err := e.cl.custom.InvokeRoute(ctx, connect.NewRequest(&v1.InvokeRouteRequest{
		Route:          positional[0],
		Port:           *port,
		Method:         *method,
		Path:           *reqPath,
		Query:          *query,
		Headers:        hdrMap,
		Body:           []byte(*body),
		TimeoutSeconds: uint32(*timeout),
	}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "HTTP %d (%s, %d ms)\n", resp.Msg.GetStatus(), resp.Msg.GetContentType(), resp.Msg.GetDurationMs())
		_, _ = w.Write(resp.Msg.GetBody())
		if len(resp.Msg.GetBody()) > 0 && resp.Msg.GetBody()[len(resp.Msg.GetBody())-1] != '\n' {
			fmt.Fprintln(w)
		}
	})
}

func runStdin(ctx context.Context, e *env, args []string) error {
	fs := e.flags("stdin")
	waitMs := fs.Uint("wait", 1500, "milliseconds to wait for output lines")
	until := fs.String("until", "", "regex to stop waiting once matched")
	positional, err := e.parse(fs, args, 2, 2, "stdin <instance> <line> [--wait MS] [--until REGEX]")
	if err != nil {
		return err
	}
	input := positional[1]
	if !strings.HasSuffix(input, "\n") {
		input += "\n"
	}
	resp, err := e.cl.instances.SendStdin(ctx, connect.NewRequest(&v1.SendStdinRequest{
		Id:         positional[0],
		Input:      input,
		WaitMs:     uint32(*waitMs),
		UntilRegex: *until,
	}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		for _, line := range resp.Msg.GetLines() {
			fmt.Fprintln(w, line)
		}
	})
}
