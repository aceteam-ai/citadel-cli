package cmd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/aceteam-ai/citadel-cli/internal/browserruntime"
	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/spf13/cobra"
)

const (
	defaultWorkspaceDiskGiB = 100
	maxWorkspaceDiskGiB     = 65536
	workspaceSeccompSuffix  = ".seccomp.json"
	workspaceProbeTimeout   = 60 * time.Second
)

var workspaceDiskPattern = regexp.MustCompile(`^[1-9][0-9]{0,5}[gG]$`)

// workspaceVolumeInUsage matches a workspace volume as the engine lists it,
// with or without the compose project prefix.
var workspaceVolumeInUsage = regexp.MustCompile(`(?:^|_)citadel-gpu-workspace-[a-f0-9]{16}$`)

// workspaceDisk is the node's disk decision for one workspace volume. The zero
// value is refused by the compose builder, so a caller that forgets to decide
// cannot produce an uncapped volume.
type workspaceDisk struct {
	limitBytes uint64
	// seccompProfile is the absolute path of the profile written by
	// writeWorkspaceSeccompProfile. A cap is not enforceable without it.
	seccompProfile string
	// uncapped is set only from the node owner's local opt-in.
	uncapped bool
}

func (d workspaceDisk) validate() error {
	if d.uncapped {
		if d.limitBytes != 0 || d.seccompProfile != "" {
			return errors.New("workspace disk cannot be both capped and uncapped")
		}
		return nil
	}
	if d.limitBytes == 0 || !filepath.IsAbs(d.seccompProfile) {
		return errors.New("workspace disk limit was not decided")
	}
	return nil
}

func workspaceDiskLimit(settings map[string]string) (uint64, error) {
	value := settings["WORKSPACE_DISK"]
	if value == "" {
		return defaultWorkspaceDiskGiB << 30, nil
	}
	if !workspaceDiskPattern.MatchString(value) {
		return 0, errors.New("invalid WORKSPACE_DISK: use whole gibibytes, for example 100g")
	}
	amount, err := strconv.ParseUint(value[:len(value)-1], 10, 32)
	if err != nil || amount > maxWorkspaceDiskGiB {
		return 0, errors.New("invalid WORKSPACE_DISK: use whole gibibytes, for example 100g")
	}
	return amount << 30, nil
}

// workspaceVolumeOptions are the local volume driver options that cap a volume
// with a filesystem project quota. Bytes avoid a unit both engines read
// differently.
func workspaceVolumeOptions(rt catalog.ContainerRuntime, limitBytes uint64) map[string]string {
	size := strconv.FormatUint(limitBytes, 10)
	if rt.IsPodman() {
		return map[string]string{"o": "size=" + size}
	}
	return map[string]string{"size": size}
}

// minWorkspaceCapPodman is the first Podman whose Docker-compatible API accepts
// the inline seccomp profile Docker Compose sends. Older ones read the profile
// as a file name, so a capped workspace cannot be created there.
const minWorkspaceCapPodman = "6.2.0"

// workspaceSeccompSupport reports why this engine cannot run a workspace under
// the seccomp profile its disk limit depends on. A Podman whose version cannot
// be read counts as unable.
func workspaceSeccompSupport(ctx context.Context, rt catalog.ContainerRuntime) error {
	if !rt.IsPodman() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, workspaceProbeTimeout)
	defer cancel()
	const need = "the limit needs a seccomp profile that Podman accepts from Docker Compose only since " + minWorkspaceCapPodman
	out, err := rt.Info(ctx, "--format", "{{.Version.Version}}").Output()
	if err != nil {
		return fmt.Errorf("%s, and this engine's version could not be read: %w", need, err)
	}
	version, err := semver.NewVersion(strings.TrimSpace(string(out)))
	if err != nil {
		return fmt.Errorf("%s, and this engine's version could not be read: %w", need, err)
	}
	if version.LessThan(semver.MustParse(minWorkspaceCapPodman)) {
		return fmt.Errorf("%s, and this engine is %s", need, version)
	}
	return nil
}

// probeWorkspaceVolume asks whether the engine can enforce a volume with these
// options, or with none, whether it can create a volume at all. It reports every
// reason at once, so the owner does not fix one only to meet the next.
func probeWorkspaceVolume(ctx context.Context, rt catalog.ContainerRuntime, options map[string]string) error {
	err := createWorkspaceProbeVolume(ctx, rt, options)
	if len(options) == 0 {
		return err
	}
	seccompErr := workspaceSeccompSupport(ctx, rt)
	if err != nil && seccompErr != nil {
		return fmt.Errorf("%w; also, %w", err, seccompErr)
	}
	if err != nil {
		return err
	}
	return seccompErr
}

// createWorkspaceProbeVolume asks the engine to create, then remove, a throwaway
// volume with these options. The engine is the authority: it alone knows its
// volume directory, that directory's filesystem and whether it may set quotas.
func createWorkspaceProbeVolume(ctx context.Context, rt catalog.ContainerRuntime, options map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, workspaceProbeTimeout)
	defer cancel()
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	name := "citadel-workspace-probe-" + hex.EncodeToString(suffix[:])
	args := []string{"create", "--driver", "local"}
	for key, value := range options {
		args = append(args, "--opt", key+"="+value)
	}
	out, err := rt.Volume(ctx, append(args, name)...).CombinedOutput()
	// Remove even after a failure: a canceled client can leave the volume.
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), workspaceProbeTimeout)
	defer stop()
	rmOut, rmErr := rt.Volume(cleanup, "rm", name).CombinedOutput()
	if err != nil {
		if detail := strings.TrimSpace(string(out)); detail != "" {
			return errors.New(detail)
		}
		return err
	}
	if rmErr != nil {
		return fmt.Errorf("remove probe volume %s: %s", name, strings.TrimSpace(string(rmOut)))
	}
	return nil
}

type workspaceVolumeProbe func(context.Context, catalog.ContainerRuntime, map[string]string) error

// decideWorkspaceDisk caps the volume wherever the engine can enforce the cap.
// Otherwise it refuses, unless the owner opted in. The opt-in path probes an
// unlimited volume too, so an engine outage is not mistaken for a missing quota.
func decideWorkspaceDisk(ctx context.Context, rt catalog.ContainerRuntime, limitBytes uint64, seccompProfile string, ownerAllowsUncapped bool, probe workspaceVolumeProbe) (workspaceDisk, error) {
	err := probe(ctx, rt, workspaceVolumeOptions(rt, limitBytes))
	if err == nil {
		return workspaceDisk{limitBytes: limitBytes, seccompProfile: seccompProfile}, nil
	}
	if ownerAllowsUncapped {
		if plainErr := probe(ctx, rt, nil); plainErr != nil {
			return workspaceDisk{}, fmt.Errorf("create workspace volume: %w", plainErr)
		}
		return workspaceDisk{uncapped: true}, nil
	}
	fix := "Put the engine's data directory on XFS mounted with the pquota option and run the engine as root, "
	if rt.IsPodman() {
		fix = "Use Podman " + minWorkspaceCapPodman + " or newer, run as root, with its data directory on XFS mounted with the pquota option (all three are needed), "
	}
	return workspaceDisk{}, fmt.Errorf("workspace refused: %s cannot enforce the %d GiB disk limit: %w. %s"+
		"or, to accept workspaces with no disk limit and only visible usage, run 'citadel permission workspace-uncapped-disk enable' on this node",
		rt.Label(), limitBytes>>30, err, fix)
}

// workspaceUncappedAllowed reads the owner's local opt-in. An unreadable
// permissions file means no opt-in.
func workspaceUncappedAllowed(dir string) bool {
	p, err := config.LoadPermissionsStrict(dir)
	return err == nil && p.WorkspaceUncappedDisk
}

// Ioctls that change a file's quota project or stop new files from inheriting
// it. The kernel lets a file's owner use them from the initial user namespace,
// so a workspace could move its own files out of the capped project.
var workspaceDeniedIoctls = []uint32{
	0x401c5820, // FS_IOC_FSSETXATTR
	0x40086602, // FS_IOC_SETFLAGS
	0x40046602, // FS_IOC32_SETFLAGS
}

type seccompArg struct {
	Index    uint   `json:"index"`
	Value    uint64 `json:"value"`
	ValueTwo uint64 `json:"valueTwo"`
	Op       string `json:"op"`
}

// allowIoctlsExcept returns alternatives (each its own allow rule) that
// together match every command except the denied ones. Seccomp has no masked
// "not equal", and a plain one compares 64 bits while the kernel reads 32, so
// setting a high bit would bypass it. Each alternative therefore matches one
// 32-bit prefix that leaves the denied set at that bit.
func allowIoctlsExcept(denied []uint32) []seccompArg {
	var allowed []seccompArg
	seen := map[[2]uint64]bool{}
	for bit := 31; bit >= 0; bit-- {
		for _, command := range denied {
			prefix := command>>bit ^ 1
			if slices.ContainsFunc(denied, func(other uint32) bool { return other>>bit == prefix }) {
				continue
			}
			mask, value := uint64(^uint32(0)<<bit), uint64(prefix<<bit)
			if key := [2]uint64{mask, value}; !seen[key] {
				seen[key] = true
				allowed = append(allowed, seccompArg{Index: 1, Value: mask, ValueTwo: value, Op: "SCMP_CMP_MASKED_EQ"})
			}
		}
	}
	return allowed
}

// workspaceSeccompProfile derives the workspace profile from the vendored
// engine default: without the browser sandbox's extra rule, and with ioctl
// narrowed to keep files in their quota project.
func workspaceSeccompProfile() ([]byte, error) {
	var profile map[string]any
	if err := json.Unmarshal(browserruntime.SeccompProfileJSON, &profile); err != nil {
		return nil, fmt.Errorf("parse seccomp profile: %w", err)
	}
	rules, _ := profile["syscalls"].([]any)
	var kept []any
	browserRules, ioctls := 0, 0
	for _, entry := range rules {
		rule, ok := entry.(map[string]any)
		if !ok {
			return nil, errors.New("unexpected seccomp rule")
		}
		if comment, _ := rule["comment"].(string); strings.HasPrefix(comment, "citadel browser-runtime") {
			browserRules++
			continue
		}
		names, _ := rule["names"].([]any)
		rule["names"] = slices.DeleteFunc(names, func(name any) bool {
			if name == "ioctl" {
				ioctls++
				return true
			}
			return false
		})
		kept = append(kept, rule)
	}
	if browserRules != 1 || ioctls != 1 {
		return nil, errors.New("vendored seccomp profile changed; review the workspace profile")
	}
	for _, arg := range allowIoctlsExcept(workspaceDeniedIoctls) {
		kept = append(kept, map[string]any{
			"names": []string{"ioctl"}, "action": "SCMP_ACT_ALLOW", "args": []seccompArg{arg},
		})
	}
	profile["syscalls"] = kept
	return json.Marshal(profile)
}

func workspaceSeccompPath(configDir string) string {
	return filepath.Join(configDir, "services", workspaceModuleName+workspaceSeccompSuffix)
}

func writeWorkspaceSeccompProfile(path string) error {
	data, err := workspaceSeccompProfile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

func newPermissionWorkspaceUncappedDiskCommand(dir func() string) *cobra.Command {
	return &cobra.Command{
		Use:   "workspace-uncapped-disk <enable|disable>",
		Short: "Allow GPU workspaces with no disk limit where one cannot be enforced (default off)",
		Long: `A GPU workspace is refused when this node's container storage cannot enforce a
disk limit. When enabled, such a workspace runs with no limit and can fill this
disk; 'citadel module workspace-usage' shows what it uses. Where a limit can be
enforced it still applies. Takes effect at the next workspace install. Only this
command changes the setting.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			enabled, err := parseEnableDisable("workspace-uncapped-disk", args[0])
			if err != nil {
				return err
			}
			p, err := config.LoadPermissionsStrict(dir())
			if err != nil {
				return errors.New("node permission settings are unreadable; no changes saved")
			}
			p.WorkspaceUncappedDisk = enabled
			if err := config.SavePermissions(dir(), p); err != nil {
				return errors.New("could not save the workspace-uncapped-disk setting")
			}
			log.Printf("[permission] audit workspace_uncapped_disk=%s actor=local via=cli", onOff(enabled))
			fmt.Fprintf(cmd.OutOrStdout(), "Workspaces with no disk limit %s. Takes effect at the next workspace install.\n", enabledLabel(enabled))
			return nil
		},
	}
}

var moduleWorkspaceUsageCmd = &cobra.Command{
	Use:   "workspace-usage",
	Short: "Show the disk space used by GPU workspace volumes",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		usage, err := workspaceUsage(cmd.Context(), catalog.SelectContainerRuntime())
		if err != nil {
			return err
		}
		fmt.Fprint(cmd.OutOrStdout(), usage)
		return nil
	},
}

func workspaceUsage(ctx context.Context, rt catalog.ContainerRuntime) (string, error) {
	names, err := rt.Volume(ctx, "ls", "-q").Output()
	if err != nil {
		return "", fmt.Errorf("list volumes: %w", err)
	}
	// Text output: podman refuses --format together with -v.
	sizes, err := rt.EngineCommandContext(ctx, "system", "df", "-v").Output()
	if err != nil {
		return "", fmt.Errorf("read volume usage: %w", err)
	}
	return formatWorkspaceUsage(string(names), string(sizes)), nil
}

func formatWorkspaceUsage(names, engineSizes string) string {
	sizes := map[string]string{}
	for _, line := range strings.Split(engineSizes, "\n") {
		// VOLUME NAME, LINKS, SIZE
		if fields := strings.Fields(line); len(fields) == 3 {
			sizes[fields[0]] = fields[2]
		}
	}
	var out strings.Builder
	for _, name := range strings.Fields(names) {
		if !workspaceVolumeInUsage.MatchString(name) {
			continue
		}
		size := sizes[name]
		if size == "" {
			// Docker leaves volumes with driver options, so every capped one, out.
			size = "size not reported by the engine (disk limit set)"
		}
		fmt.Fprintf(&out, "%s\t%s\n", name, size)
	}
	if out.Len() == 0 {
		return "No GPU workspace volumes.\n"
	}
	return out.String()
}

func init() {
	moduleCmd.AddCommand(moduleWorkspaceUsageCmd)
}
