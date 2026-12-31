// internal/proxmox/provisioner.go
//
// Provisioner turns fabric INSTANCE_* jobs (aceteam#5963) into Proxmox VE API
// calls: clone a cloud-init template, size the VM from a small instance-type
// table, inject an org-scoped mesh authkey via a cloud-init user-data snippet,
// group the customer org's instances into a PVE resource pool (used for the
// per-org instance cap), and drive start/stop/destroy/status.
//
// Mesh delivery: the platform mints a headscale authkey for the CUSTOMER org
// (org_<id>), the provision payload carries it here, and the rendered
// cloud-config installs tailscale on first boot and joins the mesh with that
// key -- so the instance lands in the customer's namespace, not the
// operator's. Renewal/revocation composes with the device-identity work
// (aceteam#5959); once its device-profile leaf issuance ships, first boot
// should additionally enroll a device identity so mesh membership becomes
// derived state. TODO(aceteam#5959): swap the one-shot authkey for the
// device-identity enrolment flow when available.
//
// Snippet delivery assumes the citadel node runs ON the PVE host (or has the
// snippets directory mounted): the PVE API cannot upload snippet files itself.
package proxmox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ProvisioningConfig configures instance provisioning on a PVE host. It lives
// under the "provisioning" key of proxmox.json.
type ProvisioningConfig struct {
	// Enabled gates the whole INSTANCE_* job family on this node.
	Enabled bool `json:"enabled"`
	// PVENode is the PVE node name to provision on (defaults to Config.NodeName).
	PVENode string `json:"pve_node,omitempty"`
	// TemplateVMID is the cloud-init template VM to clone from. Required.
	TemplateVMID int `json:"template_vmid"`
	// Storage is the target storage for full clones (optional; PVE default).
	Storage string `json:"storage,omitempty"`
	// DiskDevice is the boot disk to resize (default "scsi0").
	DiskDevice string `json:"disk_device,omitempty"`
	// SnippetsDir is the local directory backing the snippets content type of
	// SnippetsStorage (default "/var/lib/vz/snippets").
	SnippetsDir string `json:"snippets_dir,omitempty"`
	// SnippetsStorage is the PVE storage id that serves SnippetsDir (default "local").
	SnippetsStorage string `json:"snippets_storage,omitempty"`
	// LoginServer is the mesh coordination server new instances join
	// (default "https://nexus.aceteam.ai").
	LoginServer string `json:"login_server,omitempty"`
	// MaxInstancesPerOrg caps instances per customer org, enforced via the
	// org's PVE resource pool (default 3; 0 uses the default, -1 disables).
	MaxInstancesPerOrg int `json:"max_instances_per_org,omitempty"`
}

const (
	defaultDiskDevice         = "scsi0"
	defaultSnippetsDir        = "/var/lib/vz/snippets"
	defaultSnippetsStorage    = "local"
	defaultLoginServer        = "https://nexus.aceteam.ai"
	defaultMaxInstancesPerOrg = 3
	provisionTaskTimeout      = 5 * time.Minute
	snapshotRecoveryTimeout   = time.Hour
)

// Kept separate from the provision timeout so a snapshot clone can be tested
// across its first wait deadline without delaying the test.
var snapshotCloneWaitTimeout = provisionTaskTimeout

// discardTimeout bounds the whole discard of a failed snapshot clone (stop,
// delete and the delete-task wait). A variable so a test can shorten it.
var discardTimeout = 2 * provisionTaskTimeout

// ErrVerification marks a post-mutation read-back that contradicts what the job
// asked for. It is terminal rather than retryable: repeating the call cannot
// make an already-mutated guest match the contract, so the handler must fail
// the job instead of putting it back on the queue.
var ErrVerification = errors.New("state verification failed")

// ErrRefused marks a mutation the provisioner declined on purpose: the target
// is the base template, a template, or a guest that is not the instance the
// job names. Like ErrVerification it is terminal: the same job will be refused
// the same way, so the handler fails it instead of retrying.
var ErrRefused = errors.New("mutation refused")

// InstanceType describes one row of the instance sizing table.
type InstanceType struct {
	Name     string
	Cores    int
	MemoryMB int
	DiskGB   int
}

// InstanceTypes is the built-in sizing table for fabric instances. It mirrors
// the platform's tier table (models/fabric_instance.py in aceteam); keep the
// two in sync.
var InstanceTypes = map[string]InstanceType{
	"small":  {Name: "small", Cores: 1, MemoryMB: 2048, DiskGB: 20},
	"medium": {Name: "medium", Cores: 2, MemoryMB: 4096, DiskGB: 40},
	"large":  {Name: "large", Cores: 4, MemoryMB: 8192, DiskGB: 80},
	"xlarge": {Name: "xlarge", Cores: 8, MemoryMB: 16384, DiskGB: 160},
}

// ProvisionRequest is the input for provisioning one instance.
type ProvisionRequest struct {
	// InstanceID is the platform's instance UUID (used in snippet/tag names).
	InstanceID string
	// Name is the requested instance name (sanitized to DNS-safe).
	Name string
	// InstanceType selects a row of InstanceTypes.
	InstanceType string
	// OrgID is the CUSTOMER org UUID the instance belongs to.
	OrgID string
	// AuthKey is the org-scoped mesh authkey injected at first boot. Required.
	AuthKey string
	// LoginServer overrides the configured mesh coordination server (optional).
	LoginServer string
	// SSHAuthorizedKeys are added to the default user via cloud-init (optional).
	SSHAuthorizedKeys []string
}

// ProvisionResult reports a successfully provisioned instance.
type ProvisionResult struct {
	VMID     int    `json:"vmid"`
	PVENode  string `json:"pve_node"`
	Name     string `json:"name"`
	Cores    int    `json:"cores"`
	MemoryMB int    `json:"memory_mb"`
	DiskGB   int    `json:"disk_gb"`
	Pool     string `json:"pool"`
}

// InstanceRef identifies an existing instance VM. InstanceID is the platform's
// instance UUID; the lifecycle guard binds the guest's description marker to it
// so a job naming one instance cannot mutate a different one on the same node.
type InstanceRef struct {
	VMID       int
	PVENode    string
	InstanceID string
}

// InstanceStatus reports the live state of an instance VM.
type InstanceStatus struct {
	VMID          int    `json:"vmid"`
	Status        string `json:"status"`              // "running" | "stopped"
	QMPStatus     string `json:"qmpstatus,omitempty"` // QEMU's own view: "running" | "paused" | "stopped"
	UptimeSeconds int64  `json:"uptime_seconds"`
	CPUs          int    `json:"cpus"`
	MaxMemBytes   int64  `json:"max_mem_bytes"`
}

// InstanceSnapshot reports the new template VM that forks clone from.
type InstanceSnapshot struct {
	VMID     int    `json:"vmid"`
	PVENode  string `json:"pve_node"`
	Template bool   `json:"template"`
	Status   string `json:"status"`
}

// SnippetStore persists cloud-init user-data snippets where the PVE storage
// layer can see them. The live implementation writes to the snippets directory
// on the PVE host; tests use an in-memory fake.
type SnippetStore interface {
	// Write stores content under the given file name and returns the PVE
	// volume reference (e.g. "local:snippets/aceteam-<id>.yaml").
	Write(name, content string) (string, error)
	// Remove deletes a snippet by file name. Missing files are not an error.
	Remove(name string) error
}

// LocalSnippetStore writes snippets to a directory on the local filesystem
// (the PVE host's snippets dir, when citadel runs on the hypervisor).
type LocalSnippetStore struct {
	Dir     string // e.g. /var/lib/vz/snippets
	Storage string // e.g. "local"
}

// Write implements SnippetStore.
func (s *LocalSnippetStore) Write(name, content string) (string, error) {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return "", fmt.Errorf("creating snippets dir: %w", err)
	}
	path := filepath.Join(s.Dir, name)
	// 0600: the snippet carries a mesh authkey; only root on the hypervisor
	// (which already owns the VMs) should read it.
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", fmt.Errorf("writing snippet: %w", err)
	}
	return fmt.Sprintf("%s:snippets/%s", s.Storage, name), nil
}

// Remove implements SnippetStore.
func (s *LocalSnippetStore) Remove(name string) error {
	err := os.Remove(filepath.Join(s.Dir, name))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Provisioner orchestrates instance provisioning against one PVE host.
type Provisioner struct {
	client   *Client
	cfg      ProvisioningConfig
	snippets SnippetStore
	log      func(format string, args ...any)
}

// NewProvisioner builds a Provisioner. cfg.TemplateVMID and cfg.PVENode must be
// set (PVENode may be defaulted by the caller from the connection config).
func NewProvisioner(client *Client, cfg ProvisioningConfig, snippets SnippetStore, log func(format string, args ...any)) (*Provisioner, error) {
	if client == nil {
		return nil, fmt.Errorf("proxmox client is required")
	}
	if !cfg.Enabled {
		return nil, fmt.Errorf("instance provisioning is not enabled on this node")
	}
	if cfg.TemplateVMID <= 0 {
		return nil, fmt.Errorf("provisioning.template_vmid is required")
	}
	if cfg.PVENode == "" {
		return nil, fmt.Errorf("provisioning.pve_node is required")
	}
	if cfg.DiskDevice == "" {
		cfg.DiskDevice = defaultDiskDevice
	}
	if cfg.LoginServer == "" {
		cfg.LoginServer = defaultLoginServer
	}
	if cfg.MaxInstancesPerOrg == 0 {
		cfg.MaxInstancesPerOrg = defaultMaxInstancesPerOrg
	}
	if snippets == nil {
		dir := cfg.SnippetsDir
		if dir == "" {
			dir = defaultSnippetsDir
		}
		storage := cfg.SnippetsStorage
		if storage == "" {
			storage = defaultSnippetsStorage
		}
		snippets = &LocalSnippetStore{Dir: dir, Storage: storage}
	}
	if log == nil {
		log = func(string, ...any) {}
	}
	return &Provisioner{client: client, cfg: cfg, snippets: snippets, log: log}, nil
}

// PoolForOrg returns the PVE resource pool name for a customer org.
// PVE pool ids allow [A-Za-z0-9\-_.]; org UUIDs are shortened for readability.
func PoolForOrg(orgID string) string {
	id := strings.ReplaceAll(orgID, "-", "")
	if len(id) > 12 {
		id = id[:12]
	}
	return "aceteam-org-" + id
}

var nameSanitizer = regexp.MustCompile(`[^a-z0-9-]+`)

// instanceMarker is the PVE tag this node stamps on every guest it provisions.
// Lifecycle operations require it, so a job carrying an arbitrary vmid cannot
// act on a guest that is not a citadel instance.
const instanceMarker = "aceteam"

// instanceDescription returns the description Provision writes. The guard reads
// it back to bind a lifecycle job to the instance id it claims to address.
func instanceDescription(instanceID, orgID, tierName string) string {
	return fmt.Sprintf("AceTeam fabric instance %s (org %s, %s)", instanceID, orgID, tierName)
}

// instanceDescriptionPattern is the anchored shape of instanceDescription. The
// first capture is the instance id; the rest of the description is ignored so
// surrounding org or tier text can never be mistaken for an id.
var instanceDescriptionPattern = regexp.MustCompile(`^AceTeam fabric instance (\S+) \(org `)

// instanceIDFromDescription returns the id encoded in a description Provision
// wrote, or "" when the description does not carry that marker shape.
func instanceIDFromDescription(description string) string {
	m := instanceDescriptionPattern.FindStringSubmatch(description)
	if m == nil {
		return ""
	}
	return m[1]
}

// instanceIDPattern restricts instance ids to the characters Provision and the
// platform use. An id outside it (or empty) is refused before any API call.
var instanceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// sanitizeName makes a DNS-safe VM name.
func sanitizeName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	n = nameSanitizer.ReplaceAllString(n, "-")
	n = strings.Trim(n, "-")
	if len(n) > 48 {
		n = n[:48]
	}
	if n == "" {
		n = "instance"
	}
	return n
}

// snippetName returns the user-data snippet file name for an instance.
func snippetName(instanceID string) string {
	return "aceteam-" + sanitizeName(instanceID) + ".yaml"
}

// renderCloudInit renders the #cloud-config user-data that joins the instance
// to the customer org's mesh namespace on first boot.
func renderCloudInit(hostname, loginServer, authKey string, sshKeys []string) string {
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	fmt.Fprintf(&b, "hostname: %s\n", hostname)
	b.WriteString("manage_etc_hosts: true\n")
	if len(sshKeys) > 0 {
		b.WriteString("ssh_authorized_keys:\n")
		for _, k := range sshKeys {
			fmt.Fprintf(&b, "  - %s\n", strings.TrimSpace(k))
		}
	}
	b.WriteString("package_update: true\n")
	b.WriteString("runcmd:\n")
	b.WriteString("  - ['sh', '-c', 'curl -fsSL https://tailscale.com/install.sh | sh']\n")
	fmt.Fprintf(&b, "  - ['tailscale', 'up', '--login-server=%s', '--authkey=%s', '--hostname=%s']\n",
		loginServer, authKey, hostname)
	return b.String()
}

// Provision clones, sizes, mesh-enrolls, pools, and starts a new instance VM.
func (p *Provisioner) Provision(ctx context.Context, req ProvisionRequest) (*ProvisionResult, error) {
	tier, ok := InstanceTypes[strings.ToLower(strings.TrimSpace(req.InstanceType))]
	if !ok {
		return nil, fmt.Errorf("unknown instance_type %q (want one of small|medium|large|xlarge)", req.InstanceType)
	}
	if req.OrgID == "" {
		return nil, fmt.Errorf("org_id is required")
	}
	if req.AuthKey == "" {
		return nil, fmt.Errorf("authkey is required: an instance without a mesh identity is unreachable")
	}
	if req.InstanceID == "" {
		return nil, fmt.Errorf("instance_id is required")
	}

	// Per-org cap, enforced via the org's resource pool.
	pool := PoolForOrg(req.OrgID)
	if _, err := p.client.EnsurePool(ctx, pool, "AceTeam fabric instances for org "+req.OrgID); err != nil {
		return nil, err
	}
	if p.cfg.MaxInstancesPerOrg > 0 {
		members, err := p.client.GetPoolMembers(ctx, pool)
		if err != nil {
			return nil, fmt.Errorf("checking org instance cap: %w", err)
		}
		count := 0
		for _, m := range members {
			if m.Type == "qemu" {
				count++
			}
		}
		if count >= p.cfg.MaxInstancesPerOrg {
			return nil, fmt.Errorf("org %s is at its instance cap (%d) on this node", req.OrgID, p.cfg.MaxInstancesPerOrg)
		}
	}

	vmid, err := p.client.NextID(ctx)
	if err != nil {
		return nil, fmt.Errorf("allocating vmid: %w", err)
	}
	name := sanitizeName(req.Name)

	// Cloud-init user-data snippet: mesh join at first boot.
	loginServer := req.LoginServer
	if loginServer == "" {
		loginServer = p.cfg.LoginServer
	}
	snipName := snippetName(req.InstanceID)
	volRef, err := p.snippets.Write(snipName, renderCloudInit(name, loginServer, req.AuthKey, req.SSHAuthorizedKeys))
	if err != nil {
		return nil, fmt.Errorf("writing cloud-init snippet: %w", err)
	}

	p.log("INSTANCE_PROVISION: cloning template %d -> vmid %d (%s, %s)", p.cfg.TemplateVMID, vmid, name, tier.Name)
	upid, err := p.client.CloneVM(ctx, p.cfg.PVENode, p.cfg.TemplateVMID, vmid, CloneOptions{
		Name:    name,
		Full:    true,
		Storage: p.cfg.Storage,
		Pool:    pool,
	})
	if err != nil {
		_ = p.snippets.Remove(snipName)
		return nil, fmt.Errorf("cloning template: %w", err)
	}
	if err := p.client.WaitForTask(ctx, p.cfg.PVENode, upid, provisionTaskTimeout); err != nil {
		_ = p.snippets.Remove(snipName)
		return nil, fmt.Errorf("clone task: %w", err)
	}

	// From here on, failures leave a cloned VM behind; clean it up best-effort.
	fail := func(err error) (*ProvisionResult, error) {
		p.log("INSTANCE_PROVISION: rolling back vmid %d after failure: %v", vmid, err)
		p.cleanup(ctx, vmid, snipName)
		return nil, err
	}

	if err := p.client.ConfigureVM(ctx, p.cfg.PVENode, vmid, map[string]string{
		"cores":       strconv.Itoa(tier.Cores),
		"memory":      strconv.Itoa(tier.MemoryMB),
		"cicustom":    "user=" + volRef,
		"ipconfig0":   "ip=dhcp",
		"tags":        instanceMarker + ";" + PoolForOrg(req.OrgID),
		"description": instanceDescription(req.InstanceID, req.OrgID, tier.Name),
	}); err != nil {
		return fail(fmt.Errorf("configuring VM: %w", err))
	}

	if err := p.client.ResizeDisk(ctx, p.cfg.PVENode, vmid, p.cfg.DiskDevice, fmt.Sprintf("%dG", tier.DiskGB)); err != nil {
		return fail(fmt.Errorf("resizing disk: %w", err))
	}

	if err := p.client.StartGuest(ctx, p.cfg.PVENode, "qemu", vmid); err != nil {
		return fail(fmt.Errorf("starting VM: %w", err))
	}

	return &ProvisionResult{
		VMID:     vmid,
		PVENode:  p.cfg.PVENode,
		Name:     name,
		Cores:    tier.Cores,
		MemoryMB: tier.MemoryMB,
		DiskGB:   tier.DiskGB,
		Pool:     pool,
	}, nil
}

// cleanup best-effort destroys a partially provisioned VM and its snippet.
func (p *Provisioner) cleanup(ctx context.Context, vmid int, snipName string) {
	_ = p.client.StopGuest(ctx, p.cfg.PVENode, "qemu", vmid)
	if upid, err := p.client.DeleteVM(ctx, p.cfg.PVENode, vmid, true); err == nil {
		_ = p.client.WaitForTask(ctx, p.cfg.PVENode, upid, provisionTaskTimeout)
	}
	_ = p.snippets.Remove(snipName)
}

// Start starts an instance VM after confirming it is the instance the job
// addresses.
func (p *Provisioner) Start(ctx context.Context, ref InstanceRef, instanceID string) error {
	if err := p.guardInstance(ctx, ref, instanceID); err != nil {
		return err
	}
	return p.client.StartGuest(ctx, p.node(ref), "qemu", ref.VMID)
}

// Stop force-stops an instance VM after confirming it is the instance the job
// addresses.
func (p *Provisioner) Stop(ctx context.Context, ref InstanceRef, instanceID string) error {
	if err := p.guardInstance(ctx, ref, instanceID); err != nil {
		return err
	}
	return p.client.StopGuest(ctx, p.node(ref), "qemu", ref.VMID)
}

// Suspend suspends an instance VM ("qm suspend"). With toDisk the guest state
// is written to disk so the VM's RAM is released, which is what scale-to-zero
// needs; otherwise the state stays resident in RAM. It waits for the suspend
// task to finish so a caller reading the state back sees the result, not the
// pre-suspend state.
func (p *Provisioner) Suspend(ctx context.Context, ref InstanceRef, toDisk bool) error {
	node := p.node(ref)
	if err := p.guardInstance(ctx, ref, ref.InstanceID); err != nil {
		return err
	}
	upid, err := p.client.SuspendGuest(ctx, node, "qemu", ref.VMID, toDisk)
	if err != nil {
		return err
	}
	return p.waitForGuestTask(ctx, node, upid)
}

// Resume brings a suspended instance VM back. A guest suspended to RAM still
// has its image resident and QEMU reports it as status "running" with
// qmpstatus "paused", so it resumes in place; a guest suspended to disk
// reports "stopped" and has to be started again. A guest whose QMP view is
// already "running" needs no mutation. The branch is chosen from a status read
// before the call, never from what the platform thinks happened, and the task
// is awaited before returning.
func (p *Provisioner) Resume(ctx context.Context, ref InstanceRef) error {
	node := p.node(ref)
	if err := p.guardInstance(ctx, ref, ref.InstanceID); err != nil {
		return err
	}
	st, err := p.client.GetGuestStatus(ctx, node, "qemu", ref.VMID)
	if err != nil {
		return fmt.Errorf("reading VM %d status before resume: %w", ref.VMID, err)
	}
	var upid string
	switch {
	case st.QMPStatus == "paused" || st.Status == "paused":
		// Suspended to RAM: the image is resident, so resume in place.
		upid, err = p.client.ResumeGuestTask(ctx, node, "qemu", ref.VMID)
	case st.Status == "stopped":
		// Suspended to disk: there is no resident image, start the guest again.
		upid, err = p.client.StartGuestTask(ctx, node, "qemu", ref.VMID)
	case st.Status == "running" && (st.QMPStatus == "running" || st.QMPStatus == ""):
		// Already running: resume is idempotent, nothing to mutate.
		return nil
	default:
		// Any other state (a migrating or prelaunch guest, an unknown status) is
		// not one resume knows how to move from. Refuse terminally: a redelivery
		// reads the same status and would only walk the job to the DLQ.
		return fmt.Errorf("VM %d is status %q, qmpstatus %q: expected a paused or stopped guest to resume: %w",
			ref.VMID, st.Status, st.QMPStatus, ErrRefused)
	}
	if err != nil {
		return err
	}
	return p.waitForGuestTask(ctx, node, upid)
}

// waitForGuestTask waits for a lifecycle task to finish so the caller's status
// read-back observes the post-task state. A synchronous response (no UPID) has
// nothing to wait for.
func (p *Provisioner) waitForGuestTask(ctx context.Context, node, upid string) error {
	if upid == "" {
		return nil
	}
	if err := p.client.WaitForTask(ctx, node, upid, provisionTaskTimeout); err != nil {
		return fmt.Errorf("lifecycle task %s: %w", upid, err)
	}
	return nil
}

// Snapshot full-clones a stopped instance VM to a new VMID and converts the
// CLONE into a template that forks clone from ("qm template"). The instance
// itself is left untouched: converting it in place would make it unusable as a
// running instance and is not reversible. The new template's config is read
// back before reporting success.
func (p *Provisioner) Snapshot(ctx context.Context, ref InstanceRef) (*InstanceSnapshot, error) {
	node := p.node(ref)
	if err := p.guardInstance(ctx, ref, ref.InstanceID); err != nil {
		return nil, err
	}
	st, err := p.client.GetGuestStatus(ctx, node, "qemu", ref.VMID)
	if err != nil {
		return nil, fmt.Errorf("reading VM %d status before snapshot: %w", ref.VMID, err)
	}
	if st.Status != "stopped" {
		return nil, fmt.Errorf(
			"VM %d is %s: stop it (or suspend it to disk) before snapshotting: %w",
			ref.VMID, st.Status, ErrRefused)
	}

	tmplVMID, err := p.client.NextID(ctx)
	if err != nil {
		return nil, fmt.Errorf("allocating template vmid: %w", err)
	}
	upid, err := p.client.CloneVM(ctx, node, ref.VMID, tmplVMID, CloneOptions{
		Name:    fmt.Sprintf("tmpl-%d", tmplVMID),
		Full:    true,
		Storage: p.cfg.Storage,
	})
	if err != nil {
		return nil, fmt.Errorf("cloning VM %d to template VM %d: %w", ref.VMID, tmplVMID, err)
	}
	if err := p.client.WaitForTask(ctx, node, upid, snapshotCloneWaitTimeout); err != nil {
		// A stopped task with a non-OK exit has freed its VMID. Never discard
		// that VMID: another guest may already own it.
		if errors.Is(err, errTaskFailed) {
			return nil, fmt.Errorf("clone task for template VM %d: %w", tmplVMID, err)
		}
		// A timeout, cancelled caller, or failed poll leaves the clone task's
		// outcome unknown. Keep following its UPID after the job context ends.
		// A retry here could allocate another full copy of the instance disk.
		recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotRecoveryTimeout)
		defer cancel()
		var recoveryErr error
		for {
			recoveryErr = p.client.WaitForTask(recoveryCtx, node, upid, snapshotRecoveryTimeout)
			if recoveryErr == nil || errors.Is(recoveryErr, errTaskFailed) || recoveryCtx.Err() != nil {
				break
			}
			// A status request can fail transiently while the clone continues.
			// Keep polling the same UPID until it stops or recovery expires.
			select {
			case <-time.After(taskPollInterval):
			case <-recoveryCtx.Done():
			}
			if recoveryCtx.Err() != nil {
				break
			}
		}
		switch {
		case errors.Is(recoveryErr, errTaskFailed):
			// PVE removed its failed clone. The VMID may belong to someone else.
		case recoveryErr == nil:
			p.discardVMDetached(ctx, node, tmplVMID)
		default:
			p.log("INSTANCE_SNAPSHOT: clone task for VM %d could not be reconciled: %v", tmplVMID, recoveryErr)
		}
		return nil, fmt.Errorf("clone task for template VM %d interrupted (%v), recovery result %v: %w", tmplVMID, err, recoveryErr, ErrVerification)
	}
	// From here on the clone exists at tmplVMID, so every failure must discard it
	// (it would otherwise squat on a VMID the platform never hears about) and be
	// terminal: the clone has been mutated, so the handler fails the job instead
	// of retrying into a half-made template.
	discard := func(err error) (*InstanceSnapshot, error) {
		p.log("INSTANCE_SNAPSHOT: discarding clone VM %d after failure: %v", tmplVMID, err)
		p.discardVMDetached(ctx, node, tmplVMID)
		return nil, fmt.Errorf("%w: %w", err, ErrVerification)
	}
	tupid, err := p.client.ConvertToTemplate(ctx, node, tmplVMID)
	if err != nil {
		return discard(fmt.Errorf("converting clone VM %d to template: %w", tmplVMID, err))
	}
	if tupid != "" {
		if err := p.client.WaitForTask(ctx, node, tupid, provisionTaskTimeout); err != nil {
			return discard(fmt.Errorf("template task for VM %d: %w", tmplVMID, err))
		}
	}

	// Verify the durable state forks depend on, rather than trusting the task.
	cfg, err := p.client.GetGuestConfig(ctx, node, "qemu", tmplVMID)
	if err != nil {
		return discard(fmt.Errorf("reading template VM %d config after snapshot: %w", tmplVMID, err))
	}
	var conf struct {
		Template int `json:"template"`
	}
	if err := json.Unmarshal(cfg, &conf); err != nil {
		return discard(fmt.Errorf("parsing template VM %d config after snapshot: %w", tmplVMID, err))
	}
	if conf.Template != 1 {
		return discard(fmt.Errorf("clone VM %d of VM %d is not a template after snapshot", tmplVMID, ref.VMID))
	}
	return &InstanceSnapshot{VMID: tmplVMID, PVENode: node, Template: true, Status: st.Status}, nil
}

// discardVMDetached runs discardVM on a context detached from the caller's (a
// cancelled job must still clean up its clone) and bounded by discardTimeout,
// so every call, not only the delete-task wait, has a deadline.
func (p *Provisioner) discardVMDetached(ctx context.Context, node string, vmid int) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	p.discardVM(cleanupCtx, node, vmid)
}

// discardVM best-effort destroys a VM that a failed flow created (a snapshot
// clone): stop it, then delete it with purge and await the task. It must only
// run once the clone task has succeeded, because the clone then owns the VMID;
// a failed clone task frees the VMID for another guest. ctx should be detached
// from the caller's (a cancelled context must still clean up) and bounded.
func (p *Provisioner) discardVM(ctx context.Context, node string, vmid int) {
	_ = p.client.StopGuest(ctx, node, "qemu", vmid)
	upid, err := p.client.DeleteVM(ctx, node, vmid, true)
	if err != nil {
		p.log("INSTANCE_SNAPSHOT: deleting clone VM %d: %v", vmid, err)
		return
	}
	if err := p.client.WaitForTask(ctx, node, upid, provisionTaskTimeout); err != nil {
		p.log("INSTANCE_SNAPSHOT: clone VM %d delete task: %v", vmid, err)
	}
}

// Destroy stops (best-effort) and deletes an instance VM plus its snippet.
func (p *Provisioner) Destroy(ctx context.Context, ref InstanceRef, instanceID string) error {
	if err := p.guardInstance(ctx, ref, instanceID); err != nil {
		return err
	}
	node := p.node(ref)
	_ = p.client.StopGuest(ctx, node, "qemu", ref.VMID)
	upid, err := p.client.DeleteVM(ctx, node, ref.VMID, true)
	if err != nil {
		return fmt.Errorf("deleting VM %d: %w", ref.VMID, err)
	}
	if err := p.client.WaitForTask(ctx, node, upid, provisionTaskTimeout); err != nil {
		return fmt.Errorf("delete task: %w", err)
	}
	if instanceID != "" {
		_ = p.snippets.Remove(snippetName(instanceID))
	}
	return nil
}

// guardInstance is the single admission check every mutating lifecycle
// operation runs before it calls a mutating PVE endpoint. It reads the guest
// configuration (read-only) and requires both this node's instance marker tag
// and the exact instance id from the job.
func (p *Provisioner) guardInstance(ctx context.Context, ref InstanceRef, instanceID string) error {
	if instanceID == "" {
		return fmt.Errorf("refusing lifecycle op on vmid %d: instance_id is required: %w", ref.VMID, ErrRefused)
	}
	if !instanceIDPattern.MatchString(instanceID) {
		return fmt.Errorf("refusing lifecycle op on vmid %d: invalid instance_id %q: %w", ref.VMID, instanceID, ErrRefused)
	}
	if ref.VMID <= 0 {
		return fmt.Errorf("refusing lifecycle op: vmid is required: %w", ErrRefused)
	}
	if ref.VMID == p.cfg.TemplateVMID {
		return fmt.Errorf("refusing lifecycle op on vmid %d: configured base template: %w", ref.VMID, ErrRefused)
	}
	data, err := p.client.GetGuestConfig(ctx, p.node(ref), "qemu", ref.VMID)
	if err != nil {
		return fmt.Errorf("verifying instance %s on vmid %d: %w", instanceID, ref.VMID, err)
	}
	var guest struct {
		Tags        string `json:"tags"`
		Description string `json:"description"`
		Template    int    `json:"template"`
	}
	if err := json.Unmarshal(data, &guest); err != nil {
		return fmt.Errorf("verifying instance %s on vmid %d: parsing guest config: %w", instanceID, ref.VMID, err)
	}
	if guest.Template == 1 {
		return fmt.Errorf("refusing lifecycle op on vmid %d: guest is a template: %w", ref.VMID, ErrRefused)
	}
	if !hasInstanceMarker(guest.Tags) {
		return fmt.Errorf("refusing lifecycle op on vmid %d: guest has no %q instance marker: %w", ref.VMID, instanceMarker, ErrRefused)
	}
	if instanceIDFromDescription(guest.Description) != instanceID {
		return fmt.Errorf("refusing lifecycle op on vmid %d: guest is not instance %s (instance id does not match): %w", ref.VMID, instanceID, ErrRefused)
	}
	return nil
}

// hasInstanceMarker reports whether a PVE tag list contains this node's marker.
// PVE separates tags with ';'; accept commas too for hand-written configs.
func hasInstanceMarker(tags string) bool {
	for _, tag := range strings.FieldsFunc(tags, func(r rune) bool { return r == ';' || r == ',' || r == ' ' }) {
		if tag == instanceMarker {
			return true
		}
	}
	return false
}

// Status returns the live status of an instance VM.
func (p *Provisioner) Status(ctx context.Context, ref InstanceRef) (*InstanceStatus, error) {
	st, err := p.client.GetGuestStatus(ctx, p.node(ref), "qemu", ref.VMID)
	if err != nil {
		return nil, err
	}
	return &InstanceStatus{
		VMID:          ref.VMID,
		Status:        st.Status,
		QMPStatus:     st.QMPStatus,
		UptimeSeconds: st.Uptime,
		CPUs:          st.CPUs,
		MaxMemBytes:   st.MaxMem,
	}, nil
}

func (p *Provisioner) node(ref InstanceRef) string {
	if ref.PVENode != "" {
		return ref.PVENode
	}
	return p.cfg.PVENode
}
