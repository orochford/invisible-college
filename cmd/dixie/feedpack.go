package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"dixie/internal/feedpack"
	"dixie/internal/update"
	"dixie/internal/web"
)

// runFeedpack is `feedpack sign FILE.json --key KEYFILE [--out FILE.json.sig] | check [AREA...] [--url FOLDER]`:
// signing a recommended list for the data repository, and checking the published lists (no database).
func runFeedpack(args []string) error {
	usage := errors.New("usage: dixie feedpack sign FILE.json --key KEYFILE [--out FILE.json.sig] | check [--url FOLDER] [AREA...]")
	if len(args) == 0 {
		return usage
	}
	switch args[0] {
	case "sign":
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return usage
		}
		file := args[1]
		fs := flag.NewFlagSet("feedpack sign", flag.ExitOnError)
		key := fs.String("key", "", "the signing key file (dixie update keygen); it is only read")
		out := fs.String("out", file+".sig", "the signature file to write")
		fs.Parse(args[2:])
		if *key == "" {
			return usage
		}
		b, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		sig, p, err := feedpack.SignFile(b, *key)
		if err != nil {
			return err
		}
		if err := os.WriteFile(*out, sig, 0o644); err != nil {
			return err
		}
		fmt.Printf("wrote %s: %s version %d (%s), %s\n", *out, p.Area, p.Version, p.Updated, p.Summary())
		if _, ok := update.TrustedKeys()[keyIDOf(sig)]; !ok {
			fmt.Printf("note: %s is not among this build's trusted keys, so this build would refuse the list\n", keyIDOf(sig))
		}
		return nil
	case "check":
		fs := flag.NewFlagSet("feedpack check", flag.ExitOnError)
		src := fs.String("url", feedpack.SourceURL(), "the folder the lists are in (DIXIE_FEEDPACK_URL, config/feedpack.json)")
		fs.Parse(args[1:])
		areas := fs.Args()
		if len(areas) == 0 {
			areas = feedpack.Areas()
		}
		base := *src
		if base != "" && !strings.HasSuffix(base, "/") {
			base += "/"
		}
		failed := false
		for _, a := range areas {
			st, changed, err := feedpack.Fetch(context.Background(), a, base, nil)
			p, _ := feedpack.Current(a)
			what := "no list"
			if p != nil {
				what = p.Summary()
			}
			fmt.Printf("%s: %s %s (new: %v)\n", a, st.Line(), what, changed)
			if err != nil {
				fmt.Printf("  problem: %v\n", err)
				failed = true
			}
		}
		if failed {
			return errors.New("a check failed")
		}
		return nil
	}
	return usage
}

func keyIDOf(sig []byte) string {
	var s feedpack.Sig
	json.Unmarshal(sig, &s)
	return s.KeyID
}

// watchFeedList checks the recommended feed lists after delay, then every interval: each area's list is fetched
// (feedpack.Fetch), and every served area that took its pack is brought up to the current list (feedpack.Sync).
func watchFeedList(ctx context.Context, servers func() []*web.Server, delay, every time.Duration) {
	t := time.NewTimer(delay)
	defer t.Stop()
	for first := true; ; first = false {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		refreshFeedLists(ctx, servers(), first)
		t.Reset(every)
	}
}

func refreshFeedLists(ctx context.Context, srvs []*web.Server, logStatus bool) {
	areas := feedpack.Areas()
	for _, s := range srvs {
		if !slices.Contains(areas, s.Profile.Name) {
			areas = append(areas, s.Profile.Name)
		}
	}
	if base := feedpack.SourceURL(); base != "" {
		for _, a := range areas {
			st, changed, err := feedpack.Fetch(ctx, a, base, nil)
			switch {
			case err != nil:
				log.Printf("recommended feeds for %s: check failed: %v. %s", a, err, st.Line())
			case changed || logStatus:
				if l := st.Line(); l != "" {
					log.Printf("recommended feeds for %s: %s", a, l)
				}
			}
		}
	}
	for _, s := range srvs {
		p := feedpack.For(s.Profile.Name)
		if p.Empty() {
			continue
		}
		res, taken, err := feedpack.Sync(ctx, s.Pool, p)
		if err != nil {
			log.Printf("recommended feeds for %s: applying version %d: %v", s.Profile.Name, p.Version, err)
		} else if taken && len(res.Changes) > 0 {
			log.Printf("recommended feeds for %s: version %d applied: %s", s.Profile.Name, p.Version, res)
		}
	}
}
