package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"

	"gitdr.io/gitdr/internal/crypto"
	"gitdr.io/gitdr/internal/pipeline"
)

func runVerify(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	common := registerCommon(fs)
	manifest := fs.String("manifest", "", "manifest object key to verify")
	// A drill report is signed evidence and had no way to be checked: `verify -manifest` on one
	// reported "0 of 0 artifacts ok" and exited zero, because a drill report unmarshals into a
	// Manifest with no artifacts. This is the check that document deserves.
	drill := fs.String("drill", "", "drill report object key to verify, instead of -manifest")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if (*manifest == "") == (*drill == "") {
		fmt.Fprintln(os.Stderr, "verify: give exactly one of -manifest or -drill")
		return 2
	}
	cfg, log, err := common.load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	if err := cfg.Validate(); err != nil {
		log.Error("invalid config", "err", err)
		return 1
	}
	dst, err := buildDest(ctx, cfg, log)
	if err != nil {
		log.Error("destination", "err", err)
		return 1
	}
	pubPEM, err := cfg.ResolveManifestPublicKey()
	if err != nil {
		log.Error("public key", "err", err)
		return 1
	}
	pub, err := crypto.ParsePublicKey(pubPEM)
	if err != nil {
		log.Error("public key", "err", err)
		return 1
	}
	// backup.concurrency bounds verify's reads as well as a backup's repositories: the operator sized
	// it for this store and this machine, and verify adds no setting of its own.
	deps := pipeline.VerifyDeps{Dest: dst, PublicKey: pub, Logger: log, Concurrency: cfg.Backup.Concurrency}

	if *drill != "" {
		return verifyDrill(ctx, deps, *drill, common.output, log)
	}

	res, err := pipeline.Verify(ctx, deps, *manifest)
	if res != nil {
		if common.output == "json" {
			b, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(b))
		} else {
			fmt.Printf("signature valid: %v, artifacts %d/%d ok\n", res.SignatureValid, res.ArtifactsOK, res.ArtifactsChecked)
			for _, f := range res.Failures {
				fmt.Printf("  FAIL %s\n", f)
			}
			if len(res.WrittenOver) > 0 {
				fmt.Println("note: restore and drill read what gitdr stored from underneath, so an object that was only written over does not stop them")
			}
			if res.SourceLacked != "" {
				fmt.Println("note:", res.SourceLacked)
			}
		}
	}
	if err != nil {
		log.Error("verify failed", "err", err)
		return 1
	}
	return 0
}

// The drill half of `verify`. Its own function because it answers a different question and must
// not borrow the manifest result's field names: this reads nothing back out of the bucket, so
// there is no artifact count to report and inventing one would be the whole problem again.
func verifyDrill(ctx context.Context, deps pipeline.VerifyDeps, key, output string, log *slog.Logger) int {
	res, err := pipeline.VerifyDrill(ctx, deps, key)
	if res != nil {
		if output == "json" {
			b, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(b))
		} else if over := pipeline.SayWrittenOver(res.WrittenOver); res.SignatureValid || over != "" {
			if over != "" {
				fmt.Println("FAIL", over)
			} else {
				fmt.Printf("signature valid, signed by the key in this config\n")
			}
			fmt.Println(drillVerifySummary(res))
			for _, f := range res.Failures {
				fmt.Printf("  FAIL %s\n", f)
			}
			// Said out loud, because a reader who has just been told a signature is valid is one
			// step from believing more than that.
			if !res.ManifestSigned {
				fmt.Println("note: this drill did not check the manifest's own signature, so it proves those artifacts restore, not that gitdr wrote them")
			}
			fmt.Println("note: this checks the report is authentic and unaltered. It does not re-run the drill.")
		}
	}
	if err != nil {
		log.Error("verify drill failed", "err", err)
		return 1
	}
	return 0
}

// drillVerifySummary is the line that says what a verified drill report claims.
//
// It had the same fault as the drill's own summary: the drilled count, called restored, so a
// report whose every repository failed read "the report says: failed, all 1 repositories
// restored". This side sees each repository's verdict and not whether it came back - a
// repository that restored and did not match its source is a failure here too - so when
// anything failed it counts what passed, and does not guess at what restored.
func drillVerifySummary(res *pipeline.VerifyDrillResult) string {
	if len(res.Failures) == 0 {
		return fmt.Sprintf("the report says: %s, %s restored from %s",
			res.Status, drillScope(res.Drilled, res.Drilled, res.Eligible), res.ManifestKey)
	}
	return fmt.Sprintf("the report says: %s, %d of %d drilled repositories passed, from %s",
		res.Status, res.Drilled-len(res.Failures), res.Drilled, res.ManifestKey)
}
