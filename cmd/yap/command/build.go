// SPDX-FileCopyrightText: 2021-2026 Gianluca Boiano
// SPDX-License-Identifier: GPL-3.0-only

// Package command implements the YAP CLI commands including build, install, graph, and utility operations.
package command

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/M0Rf30/yap/v2/pkg/apthost"
	"github.com/M0Rf30/yap/v2/pkg/builders/common"
	"github.com/M0Rf30/yap/v2/pkg/constants"
	yapErrors "github.com/M0Rf30/yap/v2/pkg/errors"
	"github.com/M0Rf30/yap/v2/pkg/fetch"
	"github.com/M0Rf30/yap/v2/pkg/i18n"
	"github.com/M0Rf30/yap/v2/pkg/logger"
	"github.com/M0Rf30/yap/v2/pkg/parser"
	"github.com/M0Rf30/yap/v2/pkg/project"
	"github.com/M0Rf30/yap/v2/pkg/shell"
	"github.com/M0Rf30/yap/v2/pkg/signing"
	"github.com/M0Rf30/yap/v2/pkg/source"
)

// sshPassword is the local holder for the --ssh-password flag value.
var sshPassword string

// noContainer disables automatic container dispatch for build/prepare.
var noContainer bool

// compressionDeb is the local holder for the --compression-deb flag value.
var compressionDeb string

// compressionRpm is the local holder for the --compression-rpm flag value.
var compressionRpm string

// rpmFormat is the local holder for the --rpm-format flag value.
var rpmFormat int

// signKey is the local holder for the --sign-key flag value.
var signKey string

// signPassphrase is the local holder for the --sign-passphrase flag value.
var signPassphrase string

// signKeyName is the local holder for the --sign-key-name flag value.
var signKeyName string

// sign is the local holder for the --sign flag value.
var sign bool

// buildOpts holds all build configuration options from CLI flags.
var buildOpts project.BuildOptions

// buildCmd represents the command to build the entire project.
var buildCmd = &cobra.Command{
	Use:     buildCommand + " [distro] <path>",
	GroupID: buildGroup,
	Aliases: []string{"b"},
	Short:   "Build packages from yap.json project definition", // Will be set in init()
	Long:    "",                                                // Will be set in init()
	Example: "",                                                // Will be set in init()
	Args:    cobra.RangeArgs(1, 2),                             // Allow 1-2 arguments
	PreRun:  PreRunValidation,
	RunE: func(cmd *cobra.Command, args []string) error {
		// Set up signal-cancellation context for Ctrl-C / SIGTERM
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()

		// Propagate ssh-password flag value to the source package.
		source.SetSSHPassword(sshPassword)

		// Set the skip toolchain validation flag
		common.SkipToolchainValidation = buildOpts.SkipToolchainValidation

		// Propagate the apt-repo unverified-trust opt-in. The flag is
		// honoured by pkg/apthost whenever a Signed-By keyring resolves
		// to nothing, never when a present signature fails to verify.
		if buildOpts.AllowUnverifiedRepos {
			apthost.SetAllowUnverified(true)
		}

		// Set verbose flag from global flag
		shell.SetVerbose(verbose)

		// Enhanced user feedback with progress
		if verbose {
			logger.Debug(i18n.T("logger.build.starting_verbose"))
		}

		// Parse flexible arguments and auto-detect distro/codename from
		// /etc/os-release when missing.
		distro, release, fullJSONPath, userProvidedDistro, err := ResolveFlexibleDistro(args,
			"logger.build.no_distribution_specified")
		if err != nil {
			return err
		}

		if userProvidedDistro {
			logArgs := []any{"distro", distro}
			if release != "" {
				logArgs = append(logArgs, "release", release)
			}

			logArgs = append(logArgs, "path", fullJSONPath)
			logger.Info(i18n.T("logger.build.building_for_distribution"), logArgs...)
		}

		// Dispatch to container when a distro was explicitly requested and
		// we are not already inside a container. Use --no-container to skip.
		if shouldDispatchToContainer(userProvidedDistro) {
			distroTag := distro
			if release != "" {
				distroTag = distro + "-" + release
			}

			// Resolve the container IMAGE separately from the package identity:
			// distroTag (kept bare for a bare family) drives the inner yap argv
			// and therefore the release suffix, while image may be
			// release-qualified so a real builder image tag gets dispatched into.
			image, err := ResolveContainerImage(distro, release)
			if err != nil {
				return err
			}

			// Run prepare+build in a single container invocation so makedeps
			// installed by prepare are available to build. Skip prepare only
			// when the user explicitly requested -s (skip-sync) or -d (no-makedeps),
			// which implies they have already prepared the environment.
			skipPrepare := buildOpts.SkipSyncDeps || buildOpts.NoMakeDeps

			// Forward the flags that affect dependency resolution into the
			// container. Without this, extra repos (--repo), the unverified
			// trust opt-in (-U) and the cross arch (--target-arch) are lost on
			// dispatch, so vendor packages fail to resolve inside the builder.
			if sshPassword != "" {
				logger.Warn(i18n.T("logger.command.warn.ssh_password_not_forwarded"))
			}

			buildArgs := append([]string{buildCommand, distroTag, containerProjectMount},
				forwardedBuildFlagsFor(cmd, fullJSONPath)...)

			// prepare also needs --repo/--target-arch so the makedeps step can
			// see vendor repositories and the correct toolchain.
			prepareArgs := append([]string{prepareCommand, distroTag}, forwardedPrepareFlags()...)

			if RunPipelineInContainerEnv(image, fullJSONPath, buildArgs, prepareArgs,
				skipPrepare, forwardedBuildEnv()) {
				return nil
			}
		}

		// Initialize MultipleProject and attach build options
		buildOpts.Verbose = verbose
		mpc := project.MultipleProject{Opts: buildOpts}

		// Apply CLI compression flags BEFORE MultiProject() so populateProjects() picks them up
		if compressionDeb != "" {
			if err := validateCompression(compressionDeb); err != nil {
				return err
			}

			mpc.CompressionDeb = compressionDeb
		}

		if compressionRpm != "" {
			if err := validateCompression(compressionRpm); err != nil {
				return err
			}

			mpc.CompressionRpm = compressionRpm
		}

		if rpmFormat != 0 {
			if err := validateRPMFormat(rpmFormat); err != nil {
				return err
			}

			mpc.RPMFormat = rpmFormat
		}

		err = mpc.MultiProjectContext(ctx, distro, release, fullJSONPath)
		if err != nil {
			if yapErr, ok := errors.AsType[*yapErrors.YapError](err); ok {
				logStructuredError(yapErr)
			} else {
				logger.Fatal(i18n.T("logger.build.project_init_failed"), "error", err)
			}

			return err
		}

		// Apply CLI signing flags if provided
		if sign {
			// Resolve signing configuration from CLI flags, env vars, and project config
			signingCfg, err := resolveSigning(&mpc)
			if err != nil {
				return err
			}

			// Propagate signing config to all projects
			for _, proj := range mpc.Projects {
				proj.Signing = signingCfg
			}
		}

		logger.Info(i18n.T("logger.build.project_init_success"))

		// Build packages with timestamp logging
		logger.Info(i18n.T("logger.build.building_packages"))

		err = mpc.BuildAll(ctx)
		if err != nil {
			if yapErr, ok := errors.AsType[*yapErrors.YapError](err); ok {
				logStructuredError(yapErr)
			} else {
				logger.Fatal(i18n.T("logger.build.build_failed"), "error", err)
			}

			return err
		}

		logger.Info(i18n.T("logger.build.build_completed"))

		return nil
	},
}

// flagSSHPassword is the name of the --ssh-password flag.
const flagSSHPassword = "ssh-password"

// dispatchSkipFlags lists build flags that must NOT be replayed verbatim into
// the dispatched container: no-container only matters on the host, and the
// secrets travel by env (passphrase) or are unsupported (ssh password) so they
// never appear on a process command line.
var dispatchSkipFlags = map[string]bool{
	"no-container":    true,
	"sign-passphrase": true,
	flagSSHPassword:   true,
}

// forwardedBuildFlags returns the flags that must be replayed inside the
// dispatched container so the inner build matches the host invocation: every
// build flag the user explicitly set (signing, SBOM, compression, version
// overrides, range/filter flags, extra repos, ...) plus the global source
// retry budget.
func forwardedBuildFlags() []string {
	return forwardedBuildFlagsFor(buildCmd, "")
}

// forwardedBuildFlagsFor is forwardedBuildFlags with host project-dir
// awareness: an absolute --sign-key under hostDir is rewritten to its
// location below the container mount point.
func forwardedBuildFlagsFor(cmd *cobra.Command, hostDir string) []string {
	var out []string

	local := cmd.LocalFlags()

	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if !f.Changed || dispatchSkipFlags[f.Name] || local.Lookup(f.Name) == nil {
			return
		}

		values := []string{f.Value.String()}
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			values = sv.GetSlice()
		}

		for _, v := range values {
			if f.Name == "sign-key" {
				v = containerKeyPath(hostDir, v)
			}

			out = append(out, "--"+f.Name+"="+v)
		}
	})

	if fetch.MaxRetries() != fetch.DefaultMaxRetries {
		out = append(out, "--source-retries", strconv.Itoa(fetch.MaxRetries()))
	}

	return out
}

// containerKeyPath maps an absolute host path inside hostDir onto the
// container mount point; any other value is returned unchanged.
func containerKeyPath(hostDir, p string) string {
	if hostDir == "" || !filepath.IsAbs(p) {
		return p
	}

	rel, err := filepath.Rel(hostDir, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return p
	}

	return path.Join(containerProjectMount, filepath.ToSlash(rel))
}

// containerProjectMount is where the host project directory is mounted inside
// a dispatched builder container.
const containerProjectMount = "/project"

// forwardedBuildEnv returns env vars to inject into the dispatched container:
// the source mirror settings and, when signing, the passphrase. Secrets travel
// this way rather than on argv so they are not visible through `ps`.
func forwardedBuildEnv() map[string]string {
	env := map[string]string{}

	for _, name := range []string{fetch.MirrorEnv, fetch.MirrorTokenEnv} {
		if value := os.Getenv(name); value != "" {
			env[name] = value
		}
	}

	if sign {
		pass := signPassphrase
		if pass == "" {
			pass = os.Getenv("YAP_SIGN_PASSPHRASE")
		}

		if pass != "" {
			env["YAP_SIGN_PASSPHRASE"] = pass
		}
	}

	if len(env) == 0 {
		return nil
	}

	return env
}

// forwardedPrepareFlags returns the flags the chained `yap prepare` step needs
// so makedeps resolution sees the same vendor repositories and toolchain as
// the build step.
func forwardedPrepareFlags() []string {
	var out []string

	for _, r := range buildOpts.ExtraRepos {
		out = append(out, "--repo", r)
	}

	if buildOpts.TargetArch != "" {
		out = append(out, "--target-arch", buildOpts.TargetArch)
	}

	if buildOpts.SkipToolchainValidation {
		out = append(out, "--skip-toolchain-validation")
	}

	if fetch.MaxRetries() != fetch.DefaultMaxRetries {
		out = append(out, "--source-retries", strconv.Itoa(fetch.MaxRetries()))
	}

	return out
}

// validateCompression validates that the compression algorithm is supported,
// using the canonical set in pkg/constants shared with the MCP server.
func validateCompression(compression string) error {
	if constants.IsSupportedCompression(compression) {
		return nil
	}

	return yapErrors.New(
		yapErrors.ErrTypeConfiguration,
		"unsupported compression algorithm",
	).WithContext("compression", compression).
		WithOperation("validateCompression")
}

// validateRPMFormat validates the RPM package format version against the
// canonical set in pkg/constants shared with the MCP server.
func validateRPMFormat(format int) error {
	if constants.IsSupportedRPMFormat(format) {
		return nil
	}

	return yapErrors.New(
		yapErrors.ErrTypeConfiguration,
		"unsupported RPM package format (want 4 or 6)",
	).WithContext("rpm_format", format).
		WithOperation("validateRPMFormat")
}

// resolveSigning resolves the signing configuration from CLI flags,
// environment variables, and project config using the full priority chain.
func resolveSigning(mpc *project.MultipleProject) (*signing.Config, error) {
	// Get config from project if available
	configKey := ""
	configPass := ""

	if mpc.Signing != nil {
		configKey = mpc.Signing.KeyPath
		configPass = mpc.Signing.Passphrase
	}

	// Use signing.ResolveGeneric() for project-level resolution.
	// This skips format-specific env vars (YAP_DEB_KEY, YAP_APK_KEY, etc.)
	// since the actual artifact format is not yet known.
	// Format-specific resolution happens in signArtifact() for each artifact.
	resolved, err := signing.ResolveGeneric(signKey,
		signPassphrase, configKey, configPass)
	if err != nil {
		return nil, err
	}

	// Apply KeyName from CLI flag (not handled by Resolve)
	keyName := signKeyName
	if keyName == "" && mpc.Signing != nil {
		keyName = mpc.Signing.KeyName
	}

	return &signing.Config{
		Enabled:    sign,
		KeyPath:    resolved.KeyPath,
		Passphrase: resolved.Passphrase,
		KeyName:    keyName,
	}, nil
}

// logStructuredError logs a concise fatal build error.
func logStructuredError(yapErr *yapErrors.YapError) {
	pkg, _ := yapErr.Context["package"].(string)
	ver, _ := yapErr.Context["version"].(string)
	rel, _ := yapErr.Context["release"].(string)
	stage, _ := yapErr.Context["stage"].(string)

	parts := []string{i18n.T("logger.build.build_failed")}

	if pkg != "" {
		coord := pkg
		if ver != "" {
			coord += " " + ver
			if rel != "" {
				coord += "-" + rel
			}
		}

		parts = append(parts, coord)
	}

	if stage != "" {
		parts = append(parts, "(stage: "+stage+")")
	} else if yapErr.Operation != "" {
		parts = append(parts, "("+yapErr.Operation+")")
	}

	msg := strings.Join(parts, ": ")

	// Always include the error's own message; logStructuredError previously
	// only appended yapErr.Cause, so errors built with errors.New (no Cause)
	// surfaced just their Operation in parentheses and looked empty.
	if yapErr.Message != "" {
		msg += " — " + yapErr.Message
	}

	if yapErr.Cause != nil {
		msg += " — " + yapErr.Cause.Error()
	}

	logger.Fatal(msg)
}

// InitializeBuildDescriptions sets the localized descriptions for the build command.
// This must be called after i18n is initialized.
func InitializeBuildDescriptions() {
	initCommandDescriptions(buildCmd, "build", map[string]string{
		"cleanbuild":                "flags.build.cleanbuild",
		"no-build":                  "flags.build.no_build",
		commandZap:                  "flags.build.zap",
		"no-makedeps":               "flags.build.no_makedeps",
		flagSkipSync:                "flags.build.skip_sync",
		"skip-toolchain-validation": "flags.build.skip_toolchain_validation",
		"parallel":                  "flags.build.parallel",
		"pkgver":                    "flags.build.pkgver",
		"pkgrel":                    "flags.build.pkgrel",
		"ssh-password":              "flags.build.ssh_password",
		flagFrom:                    "flags.build.from",
		"to":                        "flags.build.to",
		"only":                      "flags.build.only",
		flagSkip:                    "flags.build.skip",
		"skip-deps":                 "flags.build.skip_deps",
		"target-arch":               "flags.build.target_arch",
		"sbom":                      "flags.build.sbom",
		"sbom-format":               "flags.build.sbom_format",
		"compression-deb":           "flags.build.compression_deb",
		"compression-rpm":           "flags.build.compression_rpm",
		"rpm-format":                "flags.build.rpm_format",
		"repo":                      "flags.build.repo",
		"debug-dir":                 "flags.build.debug_dir",
		"sign":                      "flags.build.sign",
		"sign-key":                  "flags.build.sign_key",
		"sign-passphrase":           "flags.build.sign_passphrase",
		"sign-key-name":             "flags.build.sign_key_name",
		"skip-hash-check":           "flags.build.skip_hash_check",
		"nocheck":                   "flags.build.nocheck",
		"allow-unverified-repos":    "flags.build.allow_unverified_repos",
	})
}

//nolint:gochecknoinits // Required for cobra command registration
func init() {
	// Command descriptions will be set later via InitializeLocalizedDescriptions()
	rootCmd.AddCommand(buildCmd)

	// Add completion for command arguments
	buildCmd.ValidArgsFunction = func(
		cmd *cobra.Command,
		args []string,
		toComplete string,
	) ([]string, cobra.ShellCompDirective) {
		switch len(args) {
		case 0:
			// First arg: distribution or path
			if strings.Contains(toComplete, "/") || toComplete == "." {
				return nil, cobra.ShellCompDirectiveFilterDirs
			}

			return ValidDistrosCompletion(cmd, args, toComplete)
		case 1:
			// Second arg: path (if first was distro)
			return nil, cobra.ShellCompDirectiveFilterDirs
		default:
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
	}

	// BUILD BEHAVIOR FLAGS
	buildCmd.Flags().BoolVarP(&buildOpts.CleanBuild,
		"cleanbuild", "c", false, "")
	buildCmd.Flags().BoolVarP(&buildOpts.NoBuild,
		"no-build", "o", false, "")
	buildCmd.Flags().BoolVarP(&buildOpts.Zap,
		"zap", "z", false, "")
	buildCmd.Flags().BoolVarP(&buildOpts.SkipHashCheck,
		"skip-hash-check", "H", false, "")
	buildCmd.Flags().BoolVarP(&buildOpts.NoCheck,
		"nocheck", "", false, "")

	// DEPENDENCY MANAGEMENT FLAGS
	buildCmd.Flags().BoolVarP(&buildOpts.NoMakeDeps,
		"no-makedeps", "d", false, "")
	buildCmd.Flags().BoolVarP(&buildOpts.SkipSyncDeps,
		flagSkipSync, "s", false, "")
	buildCmd.Flags().BoolVarP(&buildOpts.SkipToolchainValidation,
		"skip-toolchain-validation", "T", false, "")
	buildCmd.Flags().BoolVarP(&buildOpts.Parallel,
		"parallel", "P", false, "")

	// VERSION CONTROL FLAGS
	buildCmd.PersistentFlags().StringVarP(&parser.OverridePkgVer,
		"pkgver", "w", "", "")
	buildCmd.PersistentFlags().StringVarP(&parser.OverridePkgRel,
		"pkgrel", "r", "", "")

	// SOURCE ACCESS FLAGS
	buildCmd.Flags().StringVarP(&sshPassword,
		flagSSHPassword, "p", "", "")

	// BUILD RANGE CONTROL FLAGS
	buildCmd.Flags().StringVarP(&buildOpts.FromPkgName,
		flagFrom, "", "", "")
	buildCmd.Flags().StringVarP(&buildOpts.ToPkgName,
		"to", "", "", "")

	// PROJECT FILTER FLAGS
	buildCmd.Flags().StringVarP(&buildOpts.OnlyPkgNames,
		"only", "", "", "Comma-separated list of project names to build (filters yap.json)")
	buildCmd.Flags().StringVarP(&buildOpts.SkipPkgNames,
		flagSkip, "", "", "Comma-separated list of project names to skip")
	buildCmd.Flags().StringSliceVar(&buildOpts.SkipDeps,
		"skip-deps", nil, "")

	// CROSS-COMPILATION FLAGS
	buildCmd.Flags().StringVarP(&buildOpts.TargetArch,
		"target-arch", "t", "", "Target architecture for cross-compilation (e.g., arm64, armv7, x86_64)")

	// DEBUG SYMBOL FLAGS
	buildCmd.Flags().StringVarP(&buildOpts.DebugDir,
		"debug-dir", "D", "", "")

	// SBOM GENERATION FLAGS
	buildCmd.Flags().BoolVarP(&buildOpts.SBOM,
		"sbom", "S", false, "")
	buildCmd.Flags().StringVarP(&buildOpts.SBOMFormat,
		"sbom-format", "", "both", "")

	// COMPRESSION FLAGS
	buildCmd.Flags().StringVarP(&compressionDeb,
		"compression-deb", "", "zstd", "")
	buildCmd.Flags().StringVarP(&compressionRpm,
		"compression-rpm", "", "zstd", "")

	// RPM PACKAGE FORMAT
	buildCmd.Flags().IntVarP(&rpmFormat,
		"rpm-format", "", 0, "")

	// SIGNING FLAGS
	buildCmd.Flags().BoolVarP(&sign,
		"sign", "K", false, "")
	buildCmd.Flags().StringVarP(&signKey,
		"sign-key", "", "", "")
	buildCmd.Flags().StringVarP(&signPassphrase,
		"sign-passphrase", "", "", "")
	buildCmd.Flags().StringVarP(&signKeyName,
		"sign-key-name", "", "", "")

	// EXTRA REPOSITORY FLAGS
	// StringArrayVar (not StringSliceVar) so commas inside the spec are not
	// treated as multi-value separators — every --repo invocation maps to one
	// repository definition.
	buildCmd.Flags().StringArrayVar(&buildOpts.ExtraRepos,
		"repo", nil, "")

	// TRUST FLAGS
	// --allow-unverified-repos is an escape hatch for apt sources whose
	// Signed-By keyring is missing on the build host (e.g. minimal
	// containers) or which don't declare a Signed-By at all. Sources
	// that DO produce a signature which fails to verify are rejected
	// regardless of this flag.
	buildCmd.Flags().BoolVarP(&buildOpts.AllowUnverifiedRepos,
		"allow-unverified-repos", "U", false, "")

	// CONTAINER FLAGS
	buildCmd.Flags().BoolVar(&noContainer,
		"no-container", false,
		"skip container dispatch and build natively on the host")
}
