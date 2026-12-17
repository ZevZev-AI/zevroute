package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/secrets"
	"github.com/ZevZev-AI/zevroute/internal/store"
)

const maxSecretBytes = 64 << 10

func etcdClient(endpoints string) (*clientv3.Client, error) {
	if endpoints == "" {
		return nil, errors.New("--etcd is required")
	}
	return clientv3.New(clientv3.Config{Endpoints: strings.Split(endpoints, ","), DialTimeout: 5 * time.Second})
}

// secretsFlags are shared by every secrets subcommand.
type secretsFlags struct {
	fs       *flag.FlagSet
	etcd     *string
	prefix   *string
	client   *clientv3.Client
	kv       secrets.AdminKV
	cancel   context.CancelFunc
	ctx      context.Context
	username string
}

func newSecretsFlags(name string) *secretsFlags {
	fs := flag.NewFlagSet("secrets "+name, flag.ExitOnError)
	return &secretsFlags{
		fs:     fs,
		etcd:   fs.String("etcd", os.Getenv("ZEVROUTE_ETCD"), "etcd endpoints (default $ZEVROUTE_ETCD)"),
		prefix: fs.String("prefix", "/zevroute/v1", "key prefix"),
	}
}

// parse parses flags (interspersed with positional arguments) and connects.
func (f *secretsFlags) parse(args []string) ([]string, error) {
	var pos []string
	for {
		_ = f.fs.Parse(args)
		args = f.fs.Args()
		if len(args) == 0 {
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	cli, err := etcdClient(*f.etcd)
	if err != nil {
		return nil, err
	}
	f.client, f.kv = cli, store.EtcdAdmin{Client: cli}
	f.ctx, f.cancel = context.WithTimeout(context.Background(), 30*time.Second)
	f.username = os.Getenv("USER")
	return pos, nil
}

func (f *secretsFlags) close() {
	if f.cancel != nil {
		f.cancel()
	}
	if f.client != nil {
		_ = f.client.Close()
	}
}

func secretsCmd(args []string) error {
	if len(args) == 0 {
		usage()
	}
	switch args[0] {
	case "init":
		return secretsKeygen(args[1:], false)
	case "rotate":
		return secretsKeygen(args[1:], true)
	case "put":
		return secretsPut(args[1:])
	case "list":
		return secretsList(args[1:])
	case "delete":
		return secretsDelete(args[1:])
	case "activate":
		return secretsActivate(args[1:])
	case "reseal":
		return secretsReseal(args[1:])
	}
	usage()
	return nil
}

// secretsKeygen writes the private key to --out (0600, never overwritten)
// before registering its public half, so the active key is always backed up
// somewhere.
func secretsKeygen(args []string, rotate bool) error {
	name := "init"
	if rotate {
		name = "rotate"
	}
	f := newSecretsFlags(name)
	out := f.fs.String("out", "", "file to write the new private key to (must not exist)")
	if _, err := f.parse(args); err != nil {
		return err
	}
	defer f.close()
	if *out == "" {
		return errors.New("--out is required")
	}
	now := time.Now()
	kp, err := secrets.GenerateKeyPair(now)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(kp.MarshalPEM()); err == nil {
		err = file.Sync()
	}
	if cerr := file.Close(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(*out)
		return err
	}
	if rotate {
		err = secrets.AddKey(f.ctx, f.kv, *f.prefix, kp, now)
	} else {
		err = secrets.Init(f.ctx, f.kv, *f.prefix, kp, now)
	}
	if err != nil {
		_ = os.Remove(*out)
		return err
	}
	if rotate {
		fmt.Printf("standby key %s registered; private key written to %s\n", kp.KID, *out)
	} else {
		fmt.Printf("active key %s; private key written to %s\n", kp.KID, *out)
	}
	fmt.Println("Back this file up now. Without it no gateway can open secrets sealed to this key.")
	if rotate {
		fmt.Println("Next: 1) restart every gateway with --secrets-key OLD," + *out)
		fmt.Println("      2) zrctl secrets activate " + kp.KID)
		fmt.Println("      3) zrctl secrets reseal --key OLD")
		fmt.Println("      4) drop OLD from --secrets-key once `zrctl secrets list` shows no (reseal) rows")
	} else {
		fmt.Println("Next: start gateways with --secrets-key", *out)
	}
	return nil
}

// readSecret reads a value from an environment variable or stdin, never argv.
func readSecret(fromEnv string) (string, error) {
	if fromEnv != "" {
		v := os.Getenv(fromEnv)
		if v == "" {
			return "", fmt.Errorf("%s is empty", fromEnv)
		}
		return v, nil
	}
	if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprintln(os.Stderr, "enter the value, then a newline and Ctrl-D:")
	}
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxSecretBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxSecretBytes {
		return "", errors.New("value too large")
	}
	data = bytes.TrimSuffix(data, []byte("\n"))
	data = bytes.TrimSuffix(data, []byte("\r"))
	if len(data) == 0 {
		return "", errors.New("empty value")
	}
	return string(data), nil
}

func secretsPut(args []string) error {
	f := newSecretsFlags("put")
	fromEnv := f.fs.String("from-env", "", "read the value from this environment variable instead of stdin")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl secrets put ID [--from-env VAR] < value")
	}
	if !secrets.ValidID(pos[0]) {
		return fmt.Errorf("invalid secret id %q (lowercase letters, digits, . _ -)", pos[0])
	}
	value, err := readSecret(*fromEnv)
	if err != nil {
		return err
	}
	s, err := secrets.Put(f.ctx, f.kv, *f.prefix, pos[0], value, f.username, time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("stored %s (…%s) sealed to %s; reference it as secret://%s\n", pos[0], s.Last4, s.KID, pos[0])
	return nil
}

func secretsList(args []string) error {
	f := newSecretsFlags("list")
	jsonOut := f.fs.Bool("json", false, "JSON output")
	if _, err := f.parse(args); err != nil {
		return err
	}
	defer f.close()
	infos, err := secrets.List(f.ctx, f.kv, *f.prefix)
	if err != nil {
		return err
	}
	active, err := secrets.ActivePublic(f.ctx, f.kv, *f.prefix)
	if err != nil && !errors.Is(err, secrets.ErrNotInitialized) {
		return err
	}
	if *jsonOut {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"active_kid": active.KID, "secrets": infos})
	}
	if active.KID == "" {
		fmt.Println("not initialized: run zrctl secrets init")
		return nil
	}
	fmt.Println("active key:", active.KID)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tLAST4\tKEY\tBY\tCREATED")
	for _, i := range infos {
		key := i.KID
		if key != active.KID {
			key += " (reseal)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", i.ID, i.Last4, key, i.CreatedBy, i.CreatedAt.Format(time.RFC3339))
	}
	return w.Flush()
}

// activeSnapshot loads the active release (nil when none is published).
func activeSnapshot(ctx context.Context, kv secrets.AdminKV, prefix string) (*config.Snapshot, error) {
	raw, ok, err := kv.Get(ctx, prefix+store.ActiveKey)
	if err != nil || !ok {
		return nil, err
	}
	var a store.Active
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	doc, ok, err := kv.Get(ctx, prefix+store.ReleasesPrefix+a.Release)
	if err != nil || !ok {
		return nil, err
	}
	return config.Load(doc, a.Release, 0, "etcd")
}

func secretsDelete(args []string) error {
	f := newSecretsFlags("delete")
	force := f.fs.Bool("force", false, "delete even if the active release references it")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl secrets delete ID [--force]")
	}
	id := pos[0]
	if !*force {
		snap, err := activeSnapshot(f.ctx, f.kv, *f.prefix)
		if err != nil {
			return fmt.Errorf("checking the active release: %w (use --force to skip)", err)
		}
		if snap != nil {
			for _, used := range snap.SecretIDs() {
				if used == id {
					return fmt.Errorf("active release %s references secret://%s (use --force to delete anyway)", snap.Release, id)
				}
			}
		}
	}
	ok, err := secrets.Delete(f.ctx, f.kv, *f.prefix, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("secret %s not found", id)
	}
	fmt.Println("deleted", id)
	return nil
}

func secretsActivate(args []string) error {
	f := newSecretsFlags("activate")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	defer f.close()
	if len(pos) != 1 {
		return errors.New("usage: zrctl secrets activate KID")
	}
	if err := secrets.Activate(f.ctx, f.kv, *f.prefix, pos[0]); err != nil {
		return err
	}
	fmt.Printf("new secrets are now sealed to %s; run zrctl secrets reseal --key OLD to move existing ones\n", pos[0])
	return nil
}

func secretsReseal(args []string) error {
	f := newSecretsFlags("reseal")
	keys := f.fs.String("key", "", "comma-separated private key files able to open the old secrets")
	if _, err := f.parse(args); err != nil {
		return err
	}
	defer f.close()
	if *keys == "" {
		return errors.New("--key is required")
	}
	ring, err := secrets.LoadKeyring(strings.Split(*keys, ",")...)
	if err != nil {
		return err
	}
	n, failed, err := secrets.Reseal(f.ctx, f.kv, *f.prefix, ring, f.username, time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("resealed %d secrets to the active key\n", n)
	if len(failed) > 0 {
		return fmt.Errorf("could not open %d secrets with the given keys: %s", len(failed), strings.Join(failed, ", "))
	}
	return nil
}

// checkSecrets fails publish when the release references missing secrets.
func checkSecrets(ctx context.Context, cli *clientv3.Client, prefix string, snap *config.Snapshot) error {
	ids := snap.SecretIDs()
	if len(ids) == 0 {
		return nil
	}
	missing, err := secrets.Missing(ctx, store.EtcdAdmin{Client: cli}, prefix, ids)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("release references secrets that do not exist: %s (create them with zrctl secrets put, or pass --allow-missing-secrets)", strings.Join(missing, ", "))
	}
	return nil
}
