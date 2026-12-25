package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/quaywin/agys/pkg/remote"
	"github.com/spf13/cobra"
)

var (
	importAll       bool
	forceImport     bool
	importSSH       string
	importNoHistory bool
	importMirror    bool
	importRemoteDir string
)

var importCmd = &cobra.Command{
	Use:   "import [archive_path] [target_profile_name]",
	Short: "Import a profile (or all profiles) from an archive or remote SSH host",
	Long: `Restores one or all profiles from a local compressed .tar.gz archive, or pulls them directly from a remote machine over SSH.

Local archive mode:
  agys import <archive_path> [target_profile_name]
  agys import --all <archive_path>

Remote SSH mode:
  agys import --ssh <host> --all [--force] [--no-history] [--mirror]
  agys import --ssh <host> <remote_profile> [target_profile_name] [--force] [--no-history]

In SSH mode (--all), global configurations (mcp_shared.json, priorities.json, disabled.json, current)
are also imported while caches, lockfiles, and host-specific symlinks are automatically excluded.
Use --mirror with --ssh --all --force to also prune local profiles and global configs absent on the remote host.`,
	ValidArgsFunction: CompleteImportArgs,
	Args:              cobra.MaximumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if importSSH != "" {
			return runImportFromSSH(cmd.Context(), importSSH, args)
		}

		if importMirror {
			return fmt.Errorf("--mirror requires --ssh, --all, and --force")
		}

		if len(args) == 0 {
			return fmt.Errorf("must specify an archive path, or use --ssh <host>")
		}

		archivePath := args[0]

		file, err := os.Open(archivePath)
		if err != nil {
			return fmt.Errorf("failed to open archive: %w", err)
		}
		defer file.Close()

		if importAll {
			if len(args) > 1 {
				return fmt.Errorf("cannot specify a target profile name when importing all profiles (--all)")
			}

			if err := profile.ImportAll(file, forceImport); err != nil {
				return err
			}
			_ = profile.SyncAllProfilesGlobalSkills()
			_ = profile.SyncAllProfilesGitConfig()
			syncAllProfilesSharedHistory()

			fmt.Println("Successfully imported all profiles.")
			return nil
		}

		var targetName string
		if len(args) == 2 {
			targetName = args[1]
		} else {
			base := filepath.Base(archivePath)
			if strings.HasSuffix(strings.ToLower(base), ".tar.gz") {
				targetName = base[:len(base)-7]
			} else if strings.HasSuffix(strings.ToLower(base), ".tgz") {
				targetName = base[:len(base)-4]
			} else {
				ext := filepath.Ext(base)
				targetName = base[:len(base)-len(ext)]
			}
		}

		if err := profile.ImportProfile(file, targetName, forceImport); err != nil {
			return err
		}
		_ = profile.SyncAllProfilesGlobalSkills()
		_ = profile.SyncAllProfilesGitConfig()
		if pDir, pErr := profile.GetProfileDir(targetName); pErr == nil {
			_ = profile.EnsureSharedHistory(pDir)
		}

		fmt.Printf("Successfully imported profile as %q.\n", targetName)
		return nil
	},
}

func sshRemoteAgysDirExpr(remoteDir string) string {
	trimmed := strings.TrimSpace(remoteDir)
	if trimmed == "" || trimmed == "~/.agys" || trimmed == "~\\.agys" {
		return `"$HOME/.agys"`
	}
	if trimmed == "~" {
		return `"$HOME"`
	}
	if strings.HasPrefix(trimmed, "~/") {
		sub := strings.TrimPrefix(trimmed, "~/")
		return `"$HOME/"` + shellQuote(sub)
	}
	return shellQuote(trimmed)
}

func sshTarExcludeArgs(all bool, remoteProfile string, noHistory bool) []string {
	patterns := []string{
		".cache",
		".npm",
		".rustup",
		".cargo",
		".docker",
		".yarn",
		".pnpm-store",
		"node_modules",
		"Caches",
		"GPUCache",
		"DawnGraphiteCache",
		"DawnWebGPUCache",
		"Code Cache",
		"CachedData",
		"CachedProfilesData",
		"Crashpad",
		"crashes",
		"colima",
		"_lima",
		"_disks",
		".agys.lock",
		".keychain.lock",
		".quota_watcher*.lock",
		".DS_Store",
		".agys-tmp-*",
		"._*",
		"*/ide-data/logs",
		"*/ide-data/blob_storage",
	}
	if all {
		patterns = append(patterns, "profiles/*/go")
	} else if remoteProfile != "" {
		patterns = append(patterns, remoteProfile+"/go")
	}
	if noHistory {
		if all {
			patterns = append(patterns, "shared")
		}
		prefix := remoteProfile
		if all {
			prefix = "profiles/*"
		}
		if prefix != "" {
			for _, sub := range []string{
				".gemini/antigravity-cli/conversations",
				".gemini/antigravity-cli/brain",
				".gemini/antigravity/conversations",
				".gemini/antigravity/brain",
			} {
				patterns = append(patterns, prefix+"/"+sub)
			}
		}
	}

	args := make([]string, 0, len(patterns))
	for _, p := range patterns {
		args = append(args, "--exclude="+shellQuote(p))
	}
	return args
}

func buildSSHImportRemoteCmd(all bool, remoteProfile, remoteDir string, noHistory bool) string {
	agysDirExpr := sshRemoteAgysDirExpr(remoteDir)
	excludes := strings.Join(sshTarExcludeArgs(all, remoteProfile, noHistory), " ")

	var script string
	if all {
		script = fmt.Sprintf(
			`agys_dir=%s; cd "$agys_dir" || exit 1; items=""; for p in profiles shared mcp_shared.json priorities.json disabled.json current; do if [ -e "$p" ]; then items="$items $p"; fi; done; if [ -z "$items" ]; then echo "no agys data found in $agys_dir" >&2; exit 1; fi; COPYFILE_DISABLE=1 tar -czf - %s $items`,
			agysDirExpr, excludes,
		)
	} else {
		script = fmt.Sprintf(
			`prof_dir=%s/profiles; cd "$prof_dir" || exit 1; if [ ! -d %s ]; then echo "profile %s not found in $prof_dir" >&2; exit 1; fi; COPYFILE_DISABLE=1 tar -czf - %s %s`,
			agysDirExpr, shellQuote(remoteProfile), remoteProfile, excludes, shellQuote(remoteProfile),
		)
	}
	return "sh -c " + shellQuote(script)
}

func isBenignRemoteTarWarning(waitErr error, stderr string) bool {
	if waitErr == nil {
		return false
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != 1 {
		return false
	}
	lower := strings.ToLower(stderr)
	for _, fatal := range []string{
		"permission denied",
		"connection refused",
		"connection timed out",
		"could not resolve hostname",
		"no agys data found",
		"not found in",
	} {
		if strings.Contains(lower, fatal) {
			return false
		}
	}
	return true
}

func resolveSSHImportError(sshHost string, importErr, waitErr error, stderr string) error {
	errMsg := strings.TrimSpace(stderr)
	if importErr != nil {
		if strings.Contains(importErr.Error(), "already exists") || waitErr == nil {
			return importErr
		}
		if errMsg != "" {
			return fmt.Errorf("ssh import from %s failed: %s (%w)", sshHost, errMsg, waitErr)
		}
		return fmt.Errorf("ssh import from %s failed: %w (import error: %v)", sshHost, waitErr, importErr)
	}
	if waitErr == nil {
		return nil
	}
	if isBenignRemoteTarWarning(waitErr, errMsg) {
		if errMsg != "" {
			fmt.Fprintf(os.Stderr, "[agys] Warning: remote tar reported non-fatal file changes during streaming: %s\n", errMsg)
		}
		return nil
	}
	if errMsg != "" {
		return fmt.Errorf("ssh command on %s failed: %s (%w)", sshHost, errMsg, waitErr)
	}
	return fmt.Errorf("ssh command on %s failed: %w", sshHost, waitErr)
}

func reconcileDaemonsAfterImport(affectedProfiles []string) {
	if len(affectedProfiles) == 0 {
		return
	}
	affectedSet := make(map[string]bool, len(affectedProfiles))
	stoppedKeepAlives := 0
	for _, p := range affectedProfiles {
		affectedSet[p] = true
		if profile.StopKeepAlive(p) {
			stoppedKeepAlives++
		}
	}
	if stoppedKeepAlives > 0 {
		fmt.Fprintf(os.Stderr, "[agys] Stopped %d stale keep-alive process(es) for updated profile(s).\n", stoppedKeepAlives)
	}

	if daemons, err := remote.ListRunningRemoteDaemons(); err == nil && len(daemons) > 0 {
		var runningAffected []string
		for _, d := range daemons {
			if affectedSet[d.Profile] {
				runningAffected = append(runningAffected, d.Profile)
			}
		}
		if len(runningAffected) > 0 {
			fmt.Fprintf(os.Stderr, "[agys] Note: active remote daemon(s) for [%s] may still hold pre-import credentials; restart with 'agys remote restart <profile>' if needed.\n", strings.Join(runningAffected, ", "))
		}
	}
}

func runImportFromSSH(ctx context.Context, sshHost string, args []string) error {
	if ctx == nil {
		ctx = context.Background()
	}

	if importMirror && (!importAll || !forceImport) {
		return fmt.Errorf("--mirror requires --ssh, --all, and --force")
	}

	var remoteProfile string
	var targetProfile string

	if importAll {
		if len(args) > 0 {
			return fmt.Errorf("cannot specify a profile name when importing all profiles (--all)")
		}
	} else {
		if len(args) == 0 {
			return fmt.Errorf("must specify a profile name to import from SSH, or use --all")
		}
		remoteProfile = args[0]
		if err := profile.ValidateName(remoteProfile); err != nil {
			return fmt.Errorf("invalid remote profile name: %w", err)
		}
		targetProfile = remoteProfile
		if len(args) == 2 {
			targetProfile = args[1]
		}
		if err := profile.ValidateName(targetProfile); err != nil {
			return fmt.Errorf("invalid target profile name: %w", err)
		}

		exists, _, err := profile.Exists(targetProfile)
		if err != nil {
			return err
		}
		if exists && !forceImport {
			return fmt.Errorf("profile %q already exists; use --force to overwrite", targetProfile)
		}
	}

	remoteCmd := buildSSHImportRemoteCmd(importAll, remoteProfile, importRemoteDir, importNoHistory)
	sshCmd := exec.CommandContext(ctx, "ssh", sshHost, remoteCmd)

	stdoutPipe, err := sshCmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to attach stdout pipe for ssh: %w", err)
	}
	var stderrBuf bytes.Buffer
	sshCmd.Stderr = &stderrBuf

	if importAll {
		fmt.Fprintf(os.Stderr, "[agys] Streaming all profiles and global configs from %s...\n", sshHost)
	} else {
		fmt.Fprintf(os.Stderr, "[agys] Streaming profile %q from %s...\n", remoteProfile, sshHost)
	}

	if err := sshCmd.Start(); err != nil {
		return fmt.Errorf("failed to start ssh command: %w", err)
	}

	var importErr error
	var result *profile.AgysImportResult
	if importAll {
		result, importErr = profile.ImportAgysState(stdoutPipe, profile.AgysImportOptions{
			Overwrite: forceImport,
			NoHistory: importNoHistory,
			Mirror:    importMirror,
		})
	} else {
		importErr = profile.ImportProfileWithOptions(stdoutPipe, targetProfile, profile.AgysImportOptions{
			Overwrite: forceImport,
			NoHistory: importNoHistory,
		})
	}
	_ = stdoutPipe.Close()

	waitErr := sshCmd.Wait()
	if err := resolveSSHImportError(sshHost, importErr, waitErr, stderrBuf.String()); err != nil {
		return err
	}

	_ = profile.SyncAllProfilesGlobalSkills()
	_ = profile.SyncAllProfilesGitConfig()
	syncAllProfilesSharedHistory()

	if importAll {
		affected := make([]string, 0, len(result.Profiles)+len(result.PrunedProfiles))
		affected = append(affected, result.Profiles...)
		affected = append(affected, result.PrunedProfiles...)
		reconcileDaemonsAfterImport(affected)

		fmt.Printf("Successfully imported %d profile(s) from %s: %s\n", len(result.Profiles), sshHost, strings.Join(result.Profiles, ", "))
		if len(result.GlobalFiles) > 0 {
			fmt.Printf("Restored global configs: %s\n", strings.Join(result.GlobalFiles, ", "))
		}
		if len(result.PrunedProfiles) > 0 {
			fmt.Printf("Pruned local profiles absent on remote: %s\n", strings.Join(result.PrunedProfiles, ", "))
		}
		if len(result.PrunedGlobalFiles) > 0 {
			fmt.Printf("Pruned local global configs absent on remote: %s\n", strings.Join(result.PrunedGlobalFiles, ", "))
		}
		return nil
	}

	reconcileDaemonsAfterImport([]string{targetProfile})

	if targetProfile != remoteProfile {
		fmt.Printf("Successfully imported profile %q from %s as %q.\n", remoteProfile, sshHost, targetProfile)
	} else {
		fmt.Printf("Successfully imported profile %q from %s.\n", targetProfile, sshHost)
	}
	return nil
}

func syncAllProfilesSharedHistory() {
	if !profile.IsSharedHistoryEnabled() {
		return
	}
	profiles, err := profile.List()
	if err != nil {
		return
	}
	for _, p := range profiles {
		if pDir, pErr := profile.GetProfileDir(p); pErr == nil {
			_ = profile.EnsureSharedHistory(pDir)
		}
	}
}

func init() {
	importCmd.Flags().BoolVarP(&importAll, "all", "a", false, "Import all profiles (plus global configs when using --ssh)")
	importCmd.Flags().BoolVarP(&forceImport, "force", "f", false, "Overwrite existing profiles and global configs during import")
	importCmd.Flags().StringVar(&importSSH, "ssh", "", "Remote SSH host to pull profiles from (e.g. user@host or SSH alias)")
	importCmd.Flags().BoolVar(&importNoHistory, "no-history", false, "Exclude conversation transcripts and brain artifacts when importing over SSH")
	importCmd.Flags().BoolVar(&importMirror, "mirror", false, "Prune local profiles and global configs not present on the remote host (requires --ssh --all --force)")
	importCmd.Flags().StringVar(&importRemoteDir, "remote-dir", "", "Remote agys directory on the SSH host (default ~/.agys)")
	rootCmd.AddCommand(importCmd)
}
