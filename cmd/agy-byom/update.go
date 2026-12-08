package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"agy-byom/internal/config"
	"agy-byom/internal/version"
)

var (
	updateCLIClient      *http.Client
	updateCLIExecutable            = os.Executable
	updateCLIBuildOrigin           = version.BuildOrigin
	updateCLIApply                 = version.ApplyUpdate
	stdinReader          io.Reader = os.Stdin
	isInteractiveStdin             = func() bool {
		info, err := os.Stdin.Stat()
		return err == nil && info.Mode()&os.ModeCharDevice != 0
	}
)

func printUpdateUsage() {
	fmt.Print(`Usage: agy-byom update [--check] [--yes] [--force] [--repo owner/repo] [--config path] [--json]

--check only checks release metadata. --yes confirms installation without a prompt.
--force permits replacing a source build. Updates never restart processes automatically.
`)
}

func cmdUpdate(args []string) error {
	if len(args) > 0 && args[0] == "help" {
		printUpdateUsage()
		return nil
	}
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	check := fs.Bool("check", false, "Only check release metadata")
	yes := fs.Bool("yes", false, "Confirm update without prompting")
	force := fs.Bool("force", false, "Permit replacing a source build")
	repo := fs.String("repo", "", "GitHub owner/repo")
	cfgPath := fs.String("config", "", "Path to config.json vault")
	jsonOut := fs.Bool("json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUpdateUsage()
			return nil
		}
		return transferCLIError(transferJSONRequested(args), err)
	}
	fail := func(err error) error { return transferCLIError(*jsonOut, err) }
	if fs.NArg() != 0 {
		return fail(errors.New("unexpected positional arguments"))
	}
	if err := version.ValidateUpdateRepository(*repo); err != nil {
		return fail(err)
	}
	if !*check && !*yes && (*jsonOut || !isInteractiveStdin()) {
		return fail(errors.New("update requires --yes when input is non-interactive or --json is used"))
	}
	store, err := config.NewStore(*cfgPath)
	if err != nil {
		return fail(err)
	}
	repository := *repo
	if repository == "" {
		repository = store.Get().Update.Repository
	}
	if err := version.ValidateUpdateRepository(repository); err != nil {
		return fail(err)
	}
	if *check {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		info, err := version.CheckUpdateRelease(ctx, repository, version.Version, updateCLIClient)
		if err != nil {
			return fail(err)
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(map[string]any{"ok": true, "update": info}, "", "  ")
			fmt.Println(string(b))
		} else if info.UpdateAvailable {
			fmt.Printf("Update available: v%s -> v%s\n", info.CurrentVersion, info.LatestVersion)
		} else {
			fmt.Printf("agy-byom v%s is up to date (latest v%s).\n", info.CurrentVersion, info.LatestVersion)
		}
		return nil
	}
	path, err := updateCLIExecutable()
	if err != nil {
		return fail(err)
	}
	expectedHash, err := version.FileSHA256(path)
	if err != nil {
		return fail(fmt.Errorf("cannot verify current executable: %w", err))
	}
	if expectedHash == "" {
		return fail(errors.New("cannot verify current executable: empty hash"))
	}
	if !*yes {
		fmt.Print("Download and apply the verified update? [y/N] ")
		answer, err := bufio.NewReader(stdinReader).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return fail(err)
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "y", "yes":
		default:
			return fail(errors.New("update cancelled"))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 130*time.Second)
	defer cancel()
	result, err := updateCLIApply(ctx, version.UpdateOptions{Repository: repository, ExecutablePath: path, BuildOrigin: updateCLIBuildOrigin, HTTPClient: updateCLIClient, AllowSourceReplace: *force, ExpectedBinarySHA256: expectedHash})
	if err != nil {
		return fail(err)
	}
	message := "Already up to date."
	if result.Staged {
		message = "Update staged. Back up the current binary, close running agy-byom processes, then manually replace the binary with the verified staged file. If the Studio plugin is installed, run the new binary's agy-byom install-plugin, then restart Antigravity and agy-byom manually."
	} else if result.Applied {
		message = "Update applied. If the Studio plugin is installed, run the new binary's agy-byom install-plugin, then restart Antigravity and agy-byom manually."
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(map[string]any{"ok": true, "result": result, "message": message}, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	fmt.Println(message)
	if result.Staged {
		fmt.Printf("Staged file: %s\n", result.StagedPath)
	}
	if result.BackupPath != "" {
		fmt.Printf("Backup: %s\n", result.BackupPath)
	}
	return nil
}
