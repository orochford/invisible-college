package main

// `dixie update`: the packaged app's update check, download and hand-over (internal/update), run by the tray, and
// the release side's keygen and sign. Nothing here runs on its own: the tray checks once a day and on "Check for
// updates", and only the person's click on "Update to X" downloads and installs.

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"dixie/internal/update"
)

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func runUpdate(args []string) error {
	usage := fmt.Errorf("usage: dixie update check [--json] [--feed URL] [--platform P] | download [--json] [--feed URL] | install FILE [--wait-pid N] [--app PATH] [--relaunch]\n" +
		"       dixie update keygen --out FILE --id KEY_ID | sign --key FILE --version V --base-url URL --asset PLATFORM=FILE ... [--notes URL] [--page URL] --out latest.json")
	if len(args) == 0 {
		return usage
	}
	ctx := context.Background()
	switch args[0] {
	case "check", "download":
		fs := flag.NewFlagSet("update "+args[0], flag.ExitOnError)
		asJSON := fs.Bool("json", false, "print the result as JSON (for the tray)")
		feed := fs.String("feed", update.FeedURL(), "the feed (DIXIE_UPDATE_FEED, config/update.json)")
		plat := fs.String("platform", "", "check as this platform (windows-amd64, darwin-arm64, darwin-amd64); default: this one (release checks)")
		fs.Parse(args[1:])
		if *plat != "" && args[0] == "download" {
			return fmt.Errorf("--platform is for check only")
		}
		r, err := update.Checker{Feed: *feed, Current: version, Platform: *plat}.Check(ctx)
		out := map[string]any{"check": r, "self_update": update.SelfUpdate() == nil}
		if err == nil && args[0] == "download" {
			if !r.Available {
				err = fmt.Errorf("no update: %s is the newest", version)
			} else {
				last := time.Now()
				var path string
				path, err = update.Download(ctx, nil, *r.Asset, "", func(done, total int64) {
					if !*asJSON && time.Since(last) > 2*time.Second {
						last = time.Now()
						fmt.Printf("  %.0f%% of %.1f MB\n", 100*float64(done)/float64(total), float64(total)/1e6)
					}
				})
				out["file"] = path
			}
		}
		if *asJSON {
			if err != nil {
				out["error"] = err.Error()
			}
			b, _ := json.Marshal(out)
			fmt.Println(string(b))
			if err != nil {
				os.Exit(1)
			}
			return nil
		}
		if err != nil {
			return err
		}
		switch {
		case args[0] == "download":
			fmt.Printf("downloaded and verified %s: %s\n", r.Latest, out["file"])
		case r.Available:
			fmt.Printf("update available: %s (this is %s); %s, %.1f MB\n", r.Latest, version, r.Asset.URL, float64(r.Asset.Size)/1e6)
		default:
			fmt.Printf("up to date: %s (the feed has %s)\n", version, r.Latest)
		}
		return nil
	case "install":
		fs := flag.NewFlagSet("update install", flag.ExitOnError)
		wait := fs.Int("wait-pid", 0, "wait for this process (the tray) to exit first")
		app := fs.String("app", "", "macOS: the .app to replace (default: the one this runs from)")
		relaunch := fs.Bool("relaunch", true, "macOS: open the new app afterwards")
		if len(args) < 2 {
			return usage
		}
		file := args[1]
		fs.Parse(args[2:])
		// the server must not run while its files are replaced
		if err := runStop(); err != nil {
			return err
		}
		return update.Install(file, update.InstallOptions{App: *app, WaitPID: *wait, Relaunch: *relaunch,
			Logf: func(f string, a ...any) { fmt.Printf(f+"\n", a...) }})
	case "keygen":
		fs := flag.NewFlagSet("update keygen", flag.ExitOnError)
		out := fs.String("out", "", "the key file to write (mode 600; keep it out of the repo)")
		id := fs.String("id", "", "key id, e.g. release-2027-01")
		fs.Parse(args[1:])
		if *out == "" {
			return usage
		}
		pub, err := update.GenerateKey(*out, *id)
		if err != nil {
			return err
		}
		fmt.Printf("wrote %s (mode 600). Its public key, for internal/update/keys.go:\n\t%q: %q,\n", *out, *id, pub)
		return nil
	case "sign":
		fs := flag.NewFlagSet("update sign", flag.ExitOnError)
		key := fs.String("key", "", "the key file (dixie update keygen)")
		ver := fs.String("version", "", "the release's version")
		base := fs.String("base-url", "", "where the installers are published; each asset's URL is BASE/FILE-NAME")
		notes := fs.String("notes", "", "release notes URL")
		page := fs.String("page", "", "download page URL (for copies that can't update themselves)")
		out := fs.String("out", "latest.json", "the feed to write")
		var assets multiFlag
		fs.Var(&assets, "asset", "PLATFORM=FILE (windows-amd64, darwin-arm64, darwin-amd64); repeat")
		fs.Parse(args[1:])
		if *key == "" || *ver == "" || *base == "" || len(assets) == 0 {
			return usage
		}
		keyID, priv, err := update.LoadKey(*key)
		if err != nil {
			return err
		}
		p := update.Payload{Product: update.Product, Version: *ver, Released: time.Now().UTC().Format(time.RFC3339),
			NotesURL: *notes, PageURL: *page, Assets: map[string]update.Asset{}}
		for _, a := range assets {
			plat, file, ok := strings.Cut(a, "=")
			if !ok {
				return fmt.Errorf("--asset %q: want PLATFORM=FILE", a)
			}
			as, err := update.FileAsset(file, strings.TrimRight(*base, "/")+"/"+filepath.Base(file))
			if err != nil {
				return err
			}
			p.Assets[plat] = as
		}
		payload, _ := json.MarshalIndent(p, "", "  ")
		env := update.Sign(payload, keyID, priv)
		if _, err := update.Verify(env, map[string]update.PublicKey{keyID: update.PublicOf(priv)}); err != nil {
			return err
		}
		b, _ := json.MarshalIndent(env, "", "  ")
		if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
			return err
		}
		var plats []string
		for k := range p.Assets {
			plats = append(plats, k)
		}
		sort.Strings(plats)
		fmt.Printf("wrote %s: %s for %s, signed with %s\n", *out, *ver, strings.Join(plats, ", "), keyID)
		if _, ok := update.TrustedKeys()[keyID]; !ok {
			fmt.Printf("note: %s is not among this build's trusted keys, so this build would refuse the feed\n", keyID)
		}
		return nil
	}
	return usage
}
