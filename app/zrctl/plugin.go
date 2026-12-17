package zrctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/plugin"
)

func pluginCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: zrctl plugin push|inspect|run ...")
	}
	switch args[0] {
	case "push":
		return pluginPush(args[1:])
	case "inspect":
		return pluginInspect(args[1:])
	case "run":
		return pluginRun(args[1:])
	}
	return fmt.Errorf("unknown plugin command %q", args[0])
}

// localPlugin loads a module file into a throwaway host.
func localPlugin(ctx context.Context, file string, memory, timeoutMS int) (*plugin.Host, *config.CPlugin, error) {
	abs, err := filepath.Abs(file)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, nil, err
	}
	p := &config.CPlugin{Name: strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs)), SHA256: plugin.Sum(data),
		Spec: config.Plugin{URL: "file://" + abs}, Memory: memory, Timeout: time.Duration(timeoutMS) * time.Millisecond}
	h := &plugin.Host{}
	if err := h.Load(ctx, p); err != nil {
		return nil, nil, err
	}
	return h, p, nil
}

func pluginInspect(args []string) error {
	f := newCtl("plugin inspect")
	memory := f.fs.Int("memory-mib", 32, "memory limit to check the module against")
	pos, err := f.parseOffline(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl plugin inspect FILE.wasm [--memory-mib N]")
	}
	h, p, err := localPlugin(f.ctx, pos[0], *memory, 10000)
	if err != nil {
		return err
	}
	fmt.Printf("sha256: %s\nhooks:  %s\n", p.SHA256, strings.Join(h.HookList(p), ", "))
	return nil
}

// pluginRun calls one hook with a JSON document from stdin, for plugin
// authors to test a module exactly as the gateway runs it.
func pluginRun(args []string) error {
	f := newCtl("plugin run")
	memory := f.fs.Int("memory-mib", 32, "memory limit")
	timeout := f.fs.Int("timeout-ms", 1000, "hook time limit")
	pos, err := f.parseOffline(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 2 {
		return fmt.Errorf("usage: zrctl plugin run FILE.wasm HOOK < input.json  (hooks: %s)", strings.Join(plugin.Hooks, ", "))
	}
	h, p, err := localPlugin(f.ctx, pos[0], *memory, *timeout)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, plugin.MaxOutput))
	if err != nil {
		return err
	}
	var in, out json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return fmt.Errorf("stdin: %w", err)
	}
	changed, err := h.Call(f.ctx, p, pos[1], in, &out)
	if err != nil {
		return err
	}
	if !changed {
		fmt.Println("(no change)")
		return nil
	}
	fmt.Println(string(out))
	return nil
}

func pluginPush(args []string) error {
	f := newCtl("plugin push")
	name := f.fs.String("name", "", "plugin name for the printed snippet (default: file name)")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl plugin push FILE.wasm [--name N]")
	}
	// Load it first: a module the gateway cannot run is not worth storing.
	h, p, err := localPlugin(f.ctx, pos[0], 32, 10000)
	if err != nil {
		return err
	}
	data, _ := os.ReadFile(pos[0])
	sha, err := plugin.Push(f.ctx, f.kv.Get, f.kv.Put, *f.prefix, data)
	if err != nil {
		return err
	}
	if *name == "" {
		*name = p.Name
	}
	fmt.Printf("pushed %s (%d bytes; hooks: %s)\n\nplugins:\n  %s: {sha256: %s}\n", sha, len(data), strings.Join(h.HookList(p), ", "), *name, sha)
	return nil
}
