package zrctl

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

func dialectCmd(args []string) error {
	if len(args) == 0 {
		usage()
	}
	switch args[0] {
	case "list":
		builtins := config.BuiltinDialects()
		names := make([]string, 0, len(builtins))
		for n := range builtins {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Printf("%-28s %s\n", n, builtins[n])
		}
		return nil
	case "render":
		return dialectRender(args[1:])
	}
	usage()
	return nil
}

// keyPlaceholder stands in for the credential in rendered output.
const keyPlaceholder = "<credential>"

func dialectRender(args []string) error {
	fs := flag.NewFlagSet("dialect render", flag.ExitOnError)
	path := fs.String("config", "", "configuration file")
	target := fs.String("target", "", "target to render for")
	bodyPath := fs.String("body", "", "request body file (- for stdin; default: a one-line chat)")
	stream := fs.Bool("stream", false, "render the streaming request")
	scene := fs.String("scene", "", "scene name seen by dialect conditions")
	native := fs.String("native", "", "native params k=v,... (merged into zr_native)")
	_ = fs.Parse(args)
	snap, _, err := load(*path)
	if err != nil {
		return err
	}
	t := snap.Targets[*target]
	if t == nil {
		return fmt.Errorf("unknown target %q", *target)
	}
	body := []byte(`{"messages":[{"role":"user","content":"hello"}]}`)
	if t.Spec.Capabilities.Embedding {
		body = []byte(`{"input":"hello"}`)
	}
	switch *bodyPath {
	case "":
	case "-":
		if body, err = io.ReadAll(os.Stdin); err != nil {
			return err
		}
	default:
		if body, err = os.ReadFile(*bodyPath); err != nil {
			return err
		}
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return fmt.Errorf("body: %w", err)
	}
	if *stream {
		obj["stream"] = true
	}
	if *native != "" {
		nat, _ := obj[request.NativeField].(map[string]any)
		if nat == nil {
			nat = map[string]any{}
		}
		for _, kv := range strings.Split(*native, ",") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				nat[k] = v
			}
		}
		obj[request.NativeField] = nat
	}
	body, _ = json.Marshal(obj)
	parse := request.Parse
	if _, chat := obj["messages"]; !chat && obj["input"] != nil {
		parse = request.ParseEmbeddings
	}
	req, err := parse(body)
	if err != nil {
		return err
	}
	req.Features.Scene = *scene
	call := dialect.Call{Target: t, Key: credential.Key{Alias: "preview", Value: keyPlaceholder}, Req: req}
	if sc := snap.Scenes[*scene]; sc != nil {
		call.Prompt = sc.Prompts[t.Name]
	}
	rd, err := dialect.Render(call)
	if err != nil {
		return err
	}
	d := t.Provider.Dialect
	fmt.Printf("# provider %s, dialect %s (family %s), upstream model %s\n", t.Provider.Name, d.Name, rd.Family, rd.Model)
	for k, v := range req.Features.Native {
		if !t.AllowsNative(k, v) {
			fmt.Printf("# note: native %s=%s is not allowed for this target; the planner would skip it\n", k, v)
		}
	}
	if a := rd.TokenAuth(); a != "" {
		if a == "sigv4" {
			fmt.Printf("# note: auth sigv4: the gateway signs the final request (Authorization, X-Amz-Date) before sending\n")
		} else {
			fmt.Printf("# note: auth %s: the gateway exchanges the credential for an access token and adds it before sending\n", a)
		}
	}
	fmt.Printf("POST %s\n", rd.URL)
	keys := make([]string, 0, len(rd.Header))
	for k := range rd.Header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("%s: %s\n", k, strings.Join(rd.Header[k], ", "))
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, rd.Body, "", "  ") != nil {
		pretty.Write(rd.Body)
	}
	fmt.Printf("\n%s\n", pretty.String())
	return nil
}
