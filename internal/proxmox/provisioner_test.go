package proxmox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeSnippets is an in-memory SnippetStore.
type fakeSnippets struct {
	files map[string]string
}

func newFakeSnippets() *fakeSnippets {
	return &fakeSnippets{files: map[string]string{}}
}

func (f *fakeSnippets) Write(name, content string) (string, error) {
	f.files[name] = content
	return "local:snippets/" + name, nil
}

func (f *fakeSnippets) Remove(name string) error {
	delete(f.files, name)
	return nil
}

// pveMock is a stateful mock PVE API for full provisioning flows.
type pveMock struct {
	t          *testing.T
	pools      map[string][]PoolMember
	cloned     bool
	configForm url.Values
	resized    bool
	started    bool
	stopped    bool
	deleted    bool
	failClone  bool
	failResize bool

	// Lifecycle state for suspend/resume/snapshot tests.
	status            string       // status/current answer (default "running")
	qmpStatus         string       // qmpstatus/current answer (empty omits it)
	nextID            string       // cluster/nextid answer (default "105")
	configTemplate    int          // template flag returned by GET config
	noMarker          bool         // omit the provisioning marker from the description
	templateNoop      bool         // accept /template but leave the config a plain VM
	templateVMIDs     map[int]bool // VMIDs the template endpoint converted
	mutations         []string     // mutating API calls, in order
	suspended         bool
	suspendedToDisk   bool
	resumed           bool
	convertedTemplate bool

	// deferTaskState models PVE reporting the pre-task state on status/current
	// until the lifecycle task's status endpoint has been served. The pending
	// state is applied on that task GET, so a caller that does not wait for the
	// task reads back stale state.
	deferTaskState bool
	pendingStatus  string
	pendingQMP     string

	// descInstanceID is the instance id the description marker names; the
	// lifecycle guard binds the marker to the job's instance id, so tests can
	// point the description at a different instance to assert refusal.
	descInstanceID string
	// failTemplate makes the POST /template call fail.
	failTemplate bool
	// failCloneTask makes the clone task finish with an error exit status.
	failCloneTask bool
	// cloneTaskRunningPolls delays the clone result through this many polls.
	cloneTaskRunningPolls int
	// cloneTaskPollFailures makes this many clone task polls fail.
	cloneTaskPollFailures int
	// deleteTaskNeverEnds keeps every delete task reporting "running".
	deleteTaskNeverEnds bool

	// Guest identity served by GET .../config for lifecycle guard tests.
	guestTags        string
	guestDescription string
	configReads      int
}

// mutated reports whether any mutating call reached the mock.
func (m *pveMock) mutated() bool { return len(m.mutations) > 0 }

func (m *pveMock) record(r *http.Request, path string) {
	m.mutations = append(m.mutations, r.Method+" "+path)
}

// vmidFromPath returns the numeric guest id in a /qemu/<id>/... path.
func vmidFromPath(path string) int {
	for _, part := range strings.Split(path, "/") {
		if id, err := strconv.Atoi(part); err == nil {
			return id
		}
	}
	return 0
}

func (m *pveMock) handler(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	switch {
	case r.Method == http.MethodGet && path == "/pools":
		var pools []Pool
		for id := range m.pools {
			pools = append(pools, Pool{PoolID: id})
		}
		fmt.Fprintf(w, `{"data":%s}`, marshalOrDie(m.t, pools))
	case r.Method == http.MethodPost && path == "/pools":
		m.pools[r.PostForm.Get("poolid")] = nil
		w.Write([]byte(`{"data":null}`))
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/pools/"):
		id := strings.TrimPrefix(path, "/pools/")
		fmt.Fprintf(w, `{"data":{"members":%s}}`, marshalOrDie(m.t, m.pools[id]))
	case r.Method == http.MethodGet && path == "/cluster/nextid":
		id := m.nextID
		if id == "" {
			id = "105"
		}
		fmt.Fprintf(w, `{"data":%q}`, id)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/clone"):
		if m.failClone {
			http.Error(w, `{"errors":{"newid":"already exists"}}`, 400)
			return
		}
		m.record(r, path)
		m.cloned = true
		// Cloning with pool= assigns membership.
		if pool := r.PostForm.Get("pool"); pool != "" {
			m.pools[pool] = append(m.pools[pool], PoolMember{Type: "qemu", VMID: 105})
		}
		w.Write([]byte(`{"data":"UPID:pve1:0001:qmclone:"}`))
	case r.Method == http.MethodGet && strings.Contains(path, "/tasks/"):
		if strings.Contains(path, "qmclone") {
			if m.cloneTaskPollFailures > 0 {
				m.cloneTaskPollFailures--
				http.Error(w, `{"errors":"poll failed"}`, http.StatusInternalServerError)
				return
			}
			if m.cloneTaskRunningPolls > 0 {
				m.cloneTaskRunningPolls--
				w.Write([]byte(`{"data":{"status":"running"}}`))
				return
			}
		}
		if m.deleteTaskNeverEnds && strings.Contains(path, "qmdestroy") {
			w.Write([]byte(`{"data":{"status":"running"}}`))
			return
		}
		if m.failCloneTask && strings.Contains(path, "qmclone") {
			w.Write([]byte(`{"data":{"status":"stopped","exitstatus":"ERROR"}}`))
			return
		}
		if m.deferTaskState && m.pendingStatus != "" {
			m.status = m.pendingStatus
			m.qmpStatus = m.pendingQMP
			m.pendingStatus, m.pendingQMP = "", ""
		}
		w.Write([]byte(`{"data":{"status":"stopped","exitstatus":"OK"}}`))
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/config"):
		m.record(r, path)
		m.configForm = r.PostForm
		w.Write([]byte(`{"data":null}`))
	case r.Method == http.MethodPut && strings.HasSuffix(path, "/resize"):
		if m.failResize {
			http.Error(w, `{"errors":"disk not found"}`, 400)
			return
		}
		m.record(r, path)
		m.resized = true
		w.Write([]byte(`{"data":null}`))
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/status/start"):
		m.record(r, path)
		m.started = true
		if m.deferTaskState {
			m.pendingStatus, m.pendingQMP = "running", "running"
		}
		w.Write([]byte(`{"data":"UPID:pve1:0011:qmstart:105:root@pam:"}`))
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/status/stop"):
		m.record(r, path)
		m.stopped = true
		w.Write([]byte(`{"data":null}`))
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/status/suspend"):
		m.record(r, path)
		m.suspended = true
		m.suspendedToDisk = r.PostForm.Get("todisk") == "1"
		if m.deferTaskState {
			if m.suspendedToDisk {
				m.pendingStatus, m.pendingQMP = "stopped", "stopped"
			} else {
				m.pendingStatus, m.pendingQMP = "running", "paused"
			}
		}
		w.Write([]byte(`{"data":"UPID:pve1:0010:qmsuspend:105:root@pam:"}`))
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/status/resume"):
		m.record(r, path)
		m.resumed = true
		if m.deferTaskState {
			m.pendingStatus, m.pendingQMP = "running", "running"
		}
		w.Write([]byte(`{"data":"UPID:pve1:0012:qmresume:105:root@pam:"}`))
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/template"):
		if m.failTemplate {
			http.Error(w, `{"errors":"conversion failed"}`, 500)
			return
		}
		m.record(r, path)
		m.convertedTemplate = true
		if !m.templateNoop {
			if m.templateVMIDs == nil {
				m.templateVMIDs = map[int]bool{}
			}
			m.templateVMIDs[vmidFromPath(path)] = true
		}
		w.Write([]byte(`{"data":"UPID:pve1:0003:qmtemplate:"}`))
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/config"):
		m.configReads++
		desc, tags := m.guestDescription, m.guestTags
		if desc == "" {
			desc, tags = m.configDescription(), instanceMarker
		}
		tmpl := m.configTemplate
		if m.templateVMIDs[vmidFromPath(path)] {
			tmpl = 1
		}
		fmt.Fprintf(w, `{"data":{"template":%d,"description":%q,"tags":%q}}`, tmpl, desc, tags)
	case r.Method == http.MethodDelete && strings.Contains(path, "/qemu/"):
		m.record(r, path)
		m.deleted = true
		w.Write([]byte(`{"data":"UPID:pve1:0002:qmdestroy:"}`))
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/status/current"):
		status := m.status
		if status == "" {
			status = "running"
		}
		fmt.Fprintf(w, `{"data":{"status":%q,"vmid":%d,"uptime":42,"cpus":2,"maxmem":4294967296,"qmpstatus":%q}}`,
			status, vmidFromPath(path), m.qmpStatus)
	default:
		m.t.Errorf("unexpected request: %s %s", r.Method, path)
		http.Error(w, "not found", 404)
	}
}

// testInstanceID is the instance id the mock description's marker names.
const testInstanceID = "11111111-2222-3333-4444-555555555555"

// lifecycleRef is an InstanceRef the guard accepts: it carries the instance id
// the mock description's marker names.
func lifecycleRef(vmid int) InstanceRef {
	return InstanceRef{VMID: vmid, InstanceID: testInstanceID}
}

// configDescription is the description GET config reports. Instances carry the
// marker Provision writes unless a test asks for an unmarked guest or a marker
// for a different instance id.
func (m *pveMock) configDescription() string {
	if m.noMarker {
		return "some other VM"
	}
	id := m.descInstanceID
	if id == "" {
		id = testInstanceID
	}
	return instanceDescription(id, "x", "small")
}

func marshalOrDie(t *testing.T, v any) string {
	t.Helper()
	if v == nil {
		return "[]"
	}
	data := wrapData(t, v)
	return strings.TrimSuffix(strings.TrimPrefix(string(data), `{"data":`), "}")
}

func newTestProvisioner(t *testing.T, mock *pveMock, cfg ProvisioningConfig) (*Provisioner, *fakeSnippets) {
	t.Helper()
	orig := taskPollInterval
	taskPollInterval = time.Millisecond
	t.Cleanup(func() { taskPollInterval = orig })

	_, client := newTestServer(t, mock.handler)
	snips := newFakeSnippets()
	if cfg.PVENode == "" {
		cfg.PVENode = "pve1"
	}
	if cfg.TemplateVMID == 0 {
		cfg.TemplateVMID = 9000
	}
	cfg.Enabled = true
	p, err := NewProvisioner(client, cfg, snips, nil)
	if err != nil {
		t.Fatalf("NewProvisioner: %v", err)
	}
	return p, snips
}

func validRequest() ProvisionRequest {
	return ProvisionRequest{
		InstanceID:   "11111111-2222-3333-4444-555555555555",
		Name:         "My Test Box",
		InstanceType: "medium",
		OrgID:        "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		AuthKey:      "hskey-auth-test123",
		SSHAuthorizedKeys: []string{
			"ssh-ed25519 AAAA test@host",
		},
	}
}

func TestProvisionHappyPath(t *testing.T) {
	mock := &pveMock{t: t, pools: map[string][]PoolMember{}}
	p, snips := newTestProvisioner(t, mock, ProvisioningConfig{})

	res, err := p.Provision(context.Background(), validRequest())
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if res.VMID != 105 || res.PVENode != "pve1" {
		t.Errorf("unexpected result: %+v", res)
	}
	if res.Cores != 2 || res.MemoryMB != 4096 || res.DiskGB != 40 {
		t.Errorf("medium tier not applied: %+v", res)
	}
	if res.Name != "my-test-box" {
		t.Errorf("name not sanitized: %q", res.Name)
	}
	if !mock.cloned || !mock.resized || !mock.started {
		t.Errorf("lifecycle incomplete: cloned=%v resized=%v started=%v", mock.cloned, mock.resized, mock.started)
	}

	// Sizing + cloud-init config was applied.
	if mock.configForm.Get("cores") != "2" || mock.configForm.Get("memory") != "4096" {
		t.Errorf("sizing config not applied: %v", mock.configForm)
	}
	cicustom := mock.configForm.Get("cicustom")
	if !strings.HasPrefix(cicustom, "user=local:snippets/aceteam-") {
		t.Errorf("cicustom not set: %q", cicustom)
	}

	// The snippet carries the mesh join with the CUSTOMER org's authkey.
	var content string
	for _, c := range snips.files {
		content = c
	}
	if !strings.Contains(content, "hskey-auth-test123") {
		t.Error("snippet missing authkey")
	}
	if !strings.Contains(content, "--login-server=https://nexus.aceteam.ai") {
		t.Error("snippet missing login server")
	}
	if !strings.Contains(content, "ssh-ed25519 AAAA test@host") {
		t.Error("snippet missing ssh key")
	}
	if !strings.Contains(content, "hostname: my-test-box") {
		t.Error("snippet missing hostname")
	}

	// Pool created for the org.
	pool := PoolForOrg(validRequest().OrgID)
	if _, ok := mock.pools[pool]; !ok {
		t.Errorf("org pool %q not created (pools: %v)", pool, mock.pools)
	}
}

func TestProvisionRejectsUnknownTier(t *testing.T) {
	mock := &pveMock{t: t, pools: map[string][]PoolMember{}}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	req := validRequest()
	req.InstanceType = "mega"
	if _, err := p.Provision(context.Background(), req); err == nil || !strings.Contains(err.Error(), "unknown instance_type") {
		t.Fatalf("expected tier error, got %v", err)
	}
}

func TestProvisionRequiresAuthKey(t *testing.T) {
	mock := &pveMock{t: t, pools: map[string][]PoolMember{}}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	req := validRequest()
	req.AuthKey = ""
	if _, err := p.Provision(context.Background(), req); err == nil || !strings.Contains(err.Error(), "authkey is required") {
		t.Fatalf("expected authkey error, got %v", err)
	}
}

func TestProvisionEnforcesOrgCap(t *testing.T) {
	req := validRequest()
	pool := PoolForOrg(req.OrgID)
	mock := &pveMock{t: t, pools: map[string][]PoolMember{
		pool: {
			{Type: "qemu", VMID: 101},
			{Type: "qemu", VMID: 102},
		},
	}}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{MaxInstancesPerOrg: 2})
	if _, err := p.Provision(context.Background(), req); err == nil || !strings.Contains(err.Error(), "instance cap") {
		t.Fatalf("expected cap error, got %v", err)
	}
	if mock.cloned {
		t.Error("clone must not run when the org is at cap")
	}
}

func TestProvisionRollsBackOnResizeFailure(t *testing.T) {
	mock := &pveMock{t: t, pools: map[string][]PoolMember{}, failResize: true}
	p, snips := newTestProvisioner(t, mock, ProvisioningConfig{})
	if _, err := p.Provision(context.Background(), validRequest()); err == nil {
		t.Fatal("expected resize failure")
	}
	if !mock.deleted {
		t.Error("expected best-effort VM cleanup after failure")
	}
	if len(snips.files) != 0 {
		t.Error("expected snippet cleanup after failure")
	}
}

func TestProvisionCleansSnippetOnCloneFailure(t *testing.T) {
	mock := &pveMock{t: t, pools: map[string][]PoolMember{}, failClone: true}
	p, snips := newTestProvisioner(t, mock, ProvisioningConfig{})
	if _, err := p.Provision(context.Background(), validRequest()); err == nil {
		t.Fatal("expected clone failure")
	}
	if len(snips.files) != 0 {
		t.Error("expected snippet cleanup after clone failure")
	}
	if mock.deleted {
		t.Error("no VM to delete when clone itself failed")
	}
}

func TestDestroyStopsDeletesAndRemovesSnippet(t *testing.T) {
	mock := &pveMock{
		t: t, pools: map[string][]PoolMember{},
		guestTags:        instanceMarker,
		guestDescription: instanceDescription("inst-1", "org-1", "small"),
	}
	p, snips := newTestProvisioner(t, mock, ProvisioningConfig{})
	snips.files[snippetName("inst-1")] = "content"

	if err := p.Destroy(context.Background(), InstanceRef{VMID: 105}, "inst-1"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if !mock.stopped || !mock.deleted {
		t.Errorf("expected stop+delete, got stopped=%v deleted=%v", mock.stopped, mock.deleted)
	}
	if len(snips.files) != 0 {
		t.Error("expected snippet removal")
	}
}

func TestLifecycleGuardsRefuseUnmarkedGuest(t *testing.T) {
	ops := map[string]func(*Provisioner) error{
		"start":   func(p *Provisioner) error { return p.Start(context.Background(), InstanceRef{VMID: 105}, "inst-1") },
		"stop":    func(p *Provisioner) error { return p.Stop(context.Background(), InstanceRef{VMID: 105}, "inst-1") },
		"destroy": func(p *Provisioner) error { return p.Destroy(context.Background(), InstanceRef{VMID: 105}, "inst-1") },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			mock := &pveMock{
				t: t, pools: map[string][]PoolMember{},
				guestDescription: instanceDescription("inst-1", "org-1", "small"),
			}
			p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
			err := op(p)
			if err == nil || !strings.Contains(err.Error(), "instance marker") {
				t.Fatalf("expected marker refusal, got %v", err)
			}
			assertNoMutation(t, mock)
		})
	}
}

func TestLifecycleGuardsRefuseDifferentInstanceID(t *testing.T) {
	ops := map[string]func(*Provisioner) error{
		"start":   func(p *Provisioner) error { return p.Start(context.Background(), InstanceRef{VMID: 105}, "inst-2") },
		"stop":    func(p *Provisioner) error { return p.Stop(context.Background(), InstanceRef{VMID: 105}, "inst-2") },
		"destroy": func(p *Provisioner) error { return p.Destroy(context.Background(), InstanceRef{VMID: 105}, "inst-2") },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			mock := &pveMock{
				t: t, pools: map[string][]PoolMember{},
				guestTags:        instanceMarker,
				guestDescription: instanceDescription("inst-1", "org-1", "small"),
			}
			p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
			err := op(p)
			if err == nil || !strings.Contains(err.Error(), "instance id") {
				t.Fatalf("expected instance id refusal, got %v", err)
			}
			assertNoMutation(t, mock)
		})
	}
}

func TestLifecycleGuardsAllowMatchingGuest(t *testing.T) {
	ops := map[string]func(*Provisioner) error{
		"start":   func(p *Provisioner) error { return p.Start(context.Background(), InstanceRef{VMID: 105}, "inst-1") },
		"stop":    func(p *Provisioner) error { return p.Stop(context.Background(), InstanceRef{VMID: 105}, "inst-1") },
		"destroy": func(p *Provisioner) error { return p.Destroy(context.Background(), InstanceRef{VMID: 105}, "inst-1") },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			mock := &pveMock{
				t: t, pools: map[string][]PoolMember{},
				guestTags:        "aceteam;aceteam-org-abc",
				guestDescription: instanceDescription("inst-1", "org-1", "small"),
			}
			p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
			if err := op(p); err != nil {
				t.Fatalf("expected matching guest to pass: %v", err)
			}
			if mock.configReads != 1 {
				t.Errorf("expected one read-only guard lookup, got %d", mock.configReads)
			}
			if !mock.started && !mock.stopped && !mock.deleted {
				t.Error("expected the mutating operation to run")
			}
		})
	}
}

func TestLifecycleGuardsRejectDescriptionTokens(t *testing.T) {
	// The guard must parse the instance id out of the description, not accept
	// any word that happens to appear in it (org id, tier, marker text).
	for _, claimed := range []string{"org-1", "small", "instance", "fabric", "org", "AceTeam"} {
		for name, op := range map[string]func(*Provisioner) error{
			"start":   func(p *Provisioner) error { return p.Start(context.Background(), InstanceRef{VMID: 105}, claimed) },
			"stop":    func(p *Provisioner) error { return p.Stop(context.Background(), InstanceRef{VMID: 105}, claimed) },
			"destroy": func(p *Provisioner) error { return p.Destroy(context.Background(), InstanceRef{VMID: 105}, claimed) },
		} {
			t.Run(claimed+"/"+name, func(t *testing.T) {
				mock := &pveMock{
					t: t, pools: map[string][]PoolMember{},
					guestTags:        instanceMarker,
					guestDescription: instanceDescription("inst-1", "org-1", "small"),
				}
				p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
				if err := op(p); err == nil {
					t.Fatalf("expected %q to be refused, got nil", claimed)
				}
				assertNoMutation(t, mock)
			})
		}
	}
}

func TestLifecycleGuardsRejectInvalidInstanceID(t *testing.T) {
	for _, claimed := range []string{"", "inst 1", "inst/1", "inst.1", "inst@1"} {
		mock := &pveMock{
			t: t, pools: map[string][]PoolMember{},
			guestTags:        instanceMarker,
			guestDescription: instanceDescription("inst-1", "org-1", "small"),
		}
		p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
		if err := p.Destroy(context.Background(), InstanceRef{VMID: 105}, claimed); err == nil {
			t.Fatalf("expected invalid instance id %q to be refused, got nil", claimed)
		}
		assertNoMutation(t, mock)
	}
}

func assertNoMutation(t *testing.T, mock *pveMock) {
	t.Helper()
	if mock.started || mock.stopped || mock.deleted {
		t.Errorf("guard refusal still mutated the guest: started=%v stopped=%v deleted=%v",
			mock.started, mock.stopped, mock.deleted)
	}
}

func TestInstanceIdentityHelpers(t *testing.T) {
	id := "11111111-2222-3333-4444-555555555555"
	if !hasInstanceMarker("aceteam;aceteam-org-abc") {
		t.Error("expected marker tag to be recognized")
	}
	if hasInstanceMarker("prod;aceteam-org-abc") {
		t.Error("lookalike tags must not count as the marker")
	}
	desc := instanceDescription(id, "org-1", "small")
	if got := instanceIDFromDescription(desc); got != id {
		t.Errorf("round-trip of instanceDescription failed: got %q, want %q (description %q)", got, id, desc)
	}
	if got := instanceIDFromDescription(desc + " trailing"); got != id {
		t.Errorf("an id that only shares a prefix must not match: got %q", got)
	}
	if got := instanceIDFromDescription("unrelated description"); got != "" {
		t.Errorf("a description without the marker must yield no id, got %q", got)
	}
}

func TestStatus(t *testing.T) {
	mock := &pveMock{t: t, pools: map[string][]PoolMember{}}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	st, err := p.Status(context.Background(), InstanceRef{VMID: 105})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.Status != "running" || st.UptimeSeconds != 42 {
		t.Errorf("unexpected status: %+v", st)
	}
}

func TestStatusCarriesQMPStatus(t *testing.T) {
	// PVE keeps status "running" for a RAM-suspended guest and reports the real
	// state through qmpstatus; the instance status has to carry it through.
	mock := &pveMock{t: t, pools: map[string][]PoolMember{}, status: "running", qmpStatus: "paused"}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	st, err := p.Status(context.Background(), InstanceRef{VMID: 105})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.Status != "running" || st.QMPStatus != "paused" {
		t.Errorf("unexpected status: %+v", st)
	}
}

func TestNewProvisionerValidation(t *testing.T) {
	client := NewClient(ClientConfig{BaseURL: "https://example:8006"})
	cases := []struct {
		name string
		cfg  ProvisioningConfig
		want string
	}{
		{"disabled", ProvisioningConfig{}, "not enabled"},
		{"no template", ProvisioningConfig{Enabled: true, PVENode: "pve1"}, "template_vmid"},
		{"no node", ProvisioningConfig{Enabled: true, TemplateVMID: 9000}, "pve_node"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewProvisioner(client, tc.cfg, newFakeSnippets(), nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q error, got %v", tc.want, err)
			}
		})
	}
}

func TestPoolForOrg(t *testing.T) {
	got := PoolForOrg("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	if got != "aceteam-org-aaaaaaaabbbb" {
		t.Errorf("unexpected pool name: %q", got)
	}
}

func TestSanitizeName(t *testing.T) {
	cases := map[string]string{
		"My Test Box":  "my-test-box",
		"  weird__x  ": "weird-x",
		"":             "instance",
	}
	for in, want := range cases {
		if got := sanitizeName(in); got != want {
			t.Errorf("sanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSuspend(t *testing.T) {
	mock := &pveMock{t: t}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	ref := lifecycleRef(105)

	if err := p.Suspend(context.Background(), ref, false); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	if !mock.suspended || mock.suspendedToDisk {
		t.Errorf("expected a suspend to RAM, got suspended=%v toDisk=%v", mock.suspended, mock.suspendedToDisk)
	}
	if err := p.Suspend(context.Background(), ref, true); err != nil {
		t.Fatalf("Suspend(toDisk): %v", err)
	}
	if !mock.suspendedToDisk {
		t.Error("expected todisk=1 on a to-disk suspend")
	}
}

func TestResumePausedGuestResumesInPlace(t *testing.T) {
	// Suspended to RAM: PVE keeps status "running" and reports the real state
	// through qmpstatus "paused", so it resumes in place and must NOT be
	// started.
	mock := &pveMock{t: t, status: "running", qmpStatus: "paused"}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	if err := p.Resume(context.Background(), lifecycleRef(105)); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if len(mock.mutations) != 1 || mock.mutations[0] != "POST /nodes/pve1/qemu/105/status/resume" {
		t.Errorf("expected only the resume endpoint, calls: %v", mock.mutations)
	}
}

func TestResumeStoppedGuestStartsIt(t *testing.T) {
	// Suspended to disk: there is no RAM image and PVE reports the guest
	// "stopped", so resume has to go through the start endpoint instead.
	mock := &pveMock{t: t, status: "stopped"}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	if err := p.Resume(context.Background(), lifecycleRef(105)); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if len(mock.mutations) != 1 || mock.mutations[0] != "POST /nodes/pve1/qemu/105/status/start" {
		t.Errorf("expected only the start endpoint, calls: %v", mock.mutations)
	}
}

func TestResumeRunningGuestIsNoop(t *testing.T) {
	for _, qmp := range []string{"running", ""} {
		t.Run("qmpstatus="+qmp, func(t *testing.T) {
			mock := &pveMock{t: t, status: "running", qmpStatus: qmp}
			p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
			if err := p.Resume(context.Background(), lifecycleRef(105)); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			if mock.mutated() {
				t.Errorf("resuming an already running guest must not mutate it, calls: %v", mock.mutations)
			}
		})
	}
}

func TestResumeUnexpectedStateIsTerminalRefusal(t *testing.T) {
	// A guest in a state resume has no branch for must be refused with
	// ErrRefused, which the handler fails terminally, rather than a plain error
	// that is retried until the job lands in the DLQ. Nothing may be mutated.
	for _, tc := range []struct{ status, qmp string }{
		{status: "running", qmp: "inmigrate"},
		{status: "running", qmp: "prelaunch"},
		{status: "unknown"},
	} {
		t.Run(tc.status+"/"+tc.qmp, func(t *testing.T) {
			mock := &pveMock{t: t, status: tc.status, qmpStatus: tc.qmp}
			p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
			err := p.Resume(context.Background(), lifecycleRef(105))
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("expected an ErrRefused refusal, got %v", err)
			}
			if mock.mutated() {
				t.Errorf("a refused resume must not mutate the guest, calls: %v", mock.mutations)
			}
		})
	}
}

func TestSuspendWaitsForTaskBeforeReturning(t *testing.T) {
	// status/current keeps reporting the pre-suspend state until the suspend
	// task's status GET has been served; a read-back after Suspend returns must
	// already see the new state.
	cases := []struct {
		name       string
		toDisk     bool
		wantStatus string
		wantQMP    string
	}{
		{name: "to RAM", toDisk: false, wantStatus: "running", wantQMP: "paused"},
		{name: "to disk", toDisk: true, wantStatus: "stopped", wantQMP: "stopped"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &pveMock{t: t, status: "running", deferTaskState: true}
			p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
			ref := lifecycleRef(105)
			if err := p.Suspend(context.Background(), ref, tc.toDisk); err != nil {
				t.Fatalf("Suspend: %v", err)
			}
			st, err := p.Status(context.Background(), ref)
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if st.Status != tc.wantStatus || st.QMPStatus != tc.wantQMP {
				t.Errorf("read-back after suspend = status %q qmpstatus %q, want status %q qmpstatus %q"+
					" (Suspend returned before the task finished)",
					st.Status, st.QMPStatus, tc.wantStatus, tc.wantQMP)
			}
		})
	}
}

func TestResumeWaitsForTaskBeforeReturning(t *testing.T) {
	// As above, but for both resume branches: status/current reports the old
	// state until the task GET is served.
	cases := []struct {
		name       string
		status     string
		qmpStatus  string
		wantMutate string
	}{
		{
			name:       "paused guest resumes in place",
			status:     "running",
			qmpStatus:  "paused",
			wantMutate: "POST /nodes/pve1/qemu/105/status/resume",
		},
		{
			name:       "stopped guest starts again",
			status:     "stopped",
			wantMutate: "POST /nodes/pve1/qemu/105/status/start",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &pveMock{t: t, status: tc.status, qmpStatus: tc.qmpStatus, deferTaskState: true}
			p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
			ref := lifecycleRef(105)
			if err := p.Resume(context.Background(), ref); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			if len(mock.mutations) != 1 || mock.mutations[0] != tc.wantMutate {
				t.Errorf("unexpected mutations: %v", mock.mutations)
			}
			st, err := p.Status(context.Background(), ref)
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if st.Status != "running" || st.QMPStatus != "running" {
				t.Errorf("read-back after resume = status %q qmpstatus %q, want running/running"+
					" (Resume returned before the task finished)", st.Status, st.QMPStatus)
			}
		})
	}
}

func TestMutationsRefuseNonInstanceGuests(t *testing.T) {
	ops := map[string]func(*Provisioner, InstanceRef) error{
		"suspend": func(p *Provisioner, ref InstanceRef) error {
			return p.Suspend(context.Background(), ref, true)
		},
		"resume": func(p *Provisioner, ref InstanceRef) error {
			return p.Resume(context.Background(), ref)
		},
		"snapshot": func(p *Provisioner, ref InstanceRef) error {
			_, err := p.Snapshot(context.Background(), ref)
			return err
		},
	}
	cases := map[string]struct {
		configure func(*pveMock)
		vmid      int
		ref       InstanceRef
	}{
		"base template vmid": {
			vmid:      9000, // newTestProvisioner's configured TemplateVMID
			configure: func(*pveMock) {},
		},
		"guest is a template": {
			vmid: 105,
			configure: func(m *pveMock) {
				m.configTemplate = 1
			},
		},
		"guest lacks the provisioning marker": {
			vmid: 105,
			configure: func(m *pveMock) {
				m.noMarker = true
			},
		},
		"marker names a different instance": {
			vmid: 105,
			configure: func(m *pveMock) {
				m.descInstanceID = "99999999-4444-5555-6666-777777777777"
			},
		},
		"ref carries no instance id": {
			vmid:      105,
			configure: func(m *pveMock) {},
			ref:       InstanceRef{VMID: 105},
		},
	}
	for caseName, tc := range cases {
		for opName, op := range ops {
			t.Run(caseName+"/"+opName, func(t *testing.T) {
				mock := &pveMock{t: t, status: "stopped", nextID: "106"}
				tc.configure(mock)
				p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
				ref := lifecycleRef(tc.vmid)
				if tc.ref != (InstanceRef{}) {
					ref = tc.ref
				}
				err := op(p, ref)
				if err == nil {
					t.Fatal("expected the mutation to be refused")
				}
				// Refusals must be recognizable as terminal, not transient.
				if !errors.Is(err, ErrRefused) {
					t.Errorf("expected an ErrRefused refusal, got %v", err)
				}
				if mock.mutated() {
					t.Errorf("a refused mutation must not touch the hypervisor, calls: %v", mock.mutations)
				}
			})
		}
	}
}

func TestSnapshotRefusesRunningGuest(t *testing.T) {
	mock := &pveMock{t: t} // status defaults to "running"
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	_, err := p.Snapshot(context.Background(), lifecycleRef(105))
	if err == nil {
		t.Fatal("expected a refusal for a running guest")
	}
	if !strings.Contains(err.Error(), "stop it") {
		t.Errorf("expected a stop-first error, got %v", err)
	}
	// The handler maps refusals to a terminal failure, so this must carry the
	// refusal sentinel rather than look like a transient API error.
	if !errors.Is(err, ErrRefused) {
		t.Errorf("expected an ErrRefused refusal, got %v", err)
	}
	if mock.mutated() {
		t.Errorf("must not touch a running VM, calls: %v", mock.mutations)
	}
}

func TestSnapshotClonesAndTemplatesTheClone(t *testing.T) {
	mock := &pveMock{t: t, status: "stopped", nextID: "106"}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	snap, err := p.Snapshot(context.Background(), lifecycleRef(105))
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.VMID != 106 || snap.PVENode != "pve1" || !snap.Template || snap.Status != "stopped" {
		t.Errorf("unexpected snapshot result: %+v", snap)
	}
	// The clone became the template; the original VM was never converted and
	// was left alone.
	if !mock.templateVMIDs[106] {
		t.Error("expected the clone to be converted into a template")
	}
	if mock.templateVMIDs[105] {
		t.Error("the original VMID must never receive a /template call")
	}
	for _, call := range mock.mutations {
		if strings.Contains(call, "/qemu/105/template") ||
			strings.Contains(call, "/qemu/105/status/stop") ||
			strings.HasPrefix(call, "DELETE") && strings.Contains(call, "/qemu/105") {
			t.Errorf("original VM was mutated: %s", call)
		}
	}
	if mock.status != "stopped" {
		t.Errorf("original VM state changed: %q", mock.status)
	}
}

func TestSnapshotVerificationFailureIsTerminal(t *testing.T) {
	// The template call is accepted but the clone's config still says it is a
	// plain VM: reporting success would hand the platform an unusable fork
	// source, so this is a verification failure the handler must not retry.
	mock := &pveMock{t: t, status: "stopped", nextID: "106", templateNoop: true}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	_, err := p.Snapshot(context.Background(), lifecycleRef(105))
	if err == nil {
		t.Fatal("expected a fail-closed template error")
	}
	if !errors.Is(err, ErrVerification) {
		t.Errorf("expected a verification error, got %v", err)
	}
	if mock.templateVMIDs[105] {
		t.Error("the original VMID must never be converted into a template")
	}
	// The half-made clone must be discarded, not left squatting on a VMID.
	assertCloneDiscarded(t, mock)
}

// assertCloneDiscarded checks that the failed snapshot deleted the clone VM 106
// and left the original VM 105 alone.
func assertCloneDiscarded(t *testing.T, mock *pveMock) {
	t.Helper()
	var sawCloneDelete bool
	for _, call := range mock.mutations {
		if call == "DELETE /nodes/pve1/qemu/106" {
			sawCloneDelete = true
		}
		if strings.Contains(call, "/qemu/105") &&
			(strings.HasPrefix(call, "DELETE") || strings.Contains(call, "/template")) {
			t.Errorf("the original VM must never be deleted or converted: %s", call)
		}
	}
	if !sawCloneDelete {
		t.Errorf("expected the failed clone VM 106 to be deleted, calls: %v", mock.mutations)
	}
}

func TestSnapshotDiscardsCloneOnTemplateFailure(t *testing.T) {
	// The clone exists but converting it to a template fails: the clone must be
	// deleted (otherwise it squats on a VMID the platform never hears about),
	// the original must be untouched, and the error must be terminal so the
	// handler fails the job instead of retrying into a half-made template.
	mock := &pveMock{t: t, status: "stopped", nextID: "106", failTemplate: true}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	_, err := p.Snapshot(context.Background(), lifecycleRef(105))
	if err == nil {
		t.Fatal("expected a failure")
	}
	if !errors.Is(err, ErrVerification) {
		t.Errorf("expected a terminal verification error, got %v", err)
	}
	assertCloneDiscarded(t, mock)
}

func TestSnapshotDiscardIsBounded(t *testing.T) {
	// The discard after a failed template step runs on a detached context, so a
	// cancelled job still cleans up. That context must still have a deadline:
	// a delete task that never ends must not hold the job past discardTimeout.
	original := discardTimeout
	discardTimeout = 200 * time.Millisecond
	t.Cleanup(func() { discardTimeout = original })

	mock := &pveMock{t: t, status: "stopped", nextID: "106", failTemplate: true, deleteTaskNeverEnds: true}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	done := make(chan error, 1)
	go func() {
		_, err := p.Snapshot(context.Background(), lifecycleRef(105))
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrVerification) {
			t.Errorf("expected a terminal verification error, got %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Snapshot did not return: the clone discard has no deadline")
	}
	assertCloneDiscarded(t, mock)
}

func TestSnapshotCloneTaskFailureDoesNotTouchVMID(t *testing.T) {
	// A failed clone task means PVE has already removed the half-made clone, so
	// the VMID is free again and may now hold another guest. This job must not
	// stop or delete whatever holds it, and nothing was mutated, so the error
	// stays retryable.
	mock := &pveMock{t: t, status: "stopped", nextID: "106", failCloneTask: true}
	p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
	_, err := p.Snapshot(context.Background(), lifecycleRef(105))
	if err == nil {
		t.Fatal("expected a failure")
	}
	if errors.Is(err, ErrVerification) || errors.Is(err, ErrRefused) {
		t.Errorf("a failed clone with no mutation by this job is retryable, got %v", err)
	}
	for _, call := range mock.mutations {
		if strings.Contains(call, "/qemu/106") {
			t.Errorf("a failed clone must not touch VMID 106, which PVE freed: %s", call)
		}
		if strings.Contains(call, "/template") {
			t.Errorf("a failed clone must never reach the template endpoint: %s", call)
		}
	}
}

func TestSnapshotInterruptedCloneWaitReconcilesTask(t *testing.T) {
	for _, tc := range []struct {
		name               string
		pollFailures       int
		failedTask         bool
		wantCloneDiscarded bool
	}{
		{name: "deadline then success", wantCloneDiscarded: true},
		{name: "poll errors then success", pollFailures: 2, wantCloneDiscarded: true},
		{name: "deadline then failed task", failedTask: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalTimeout := snapshotCloneWaitTimeout
			snapshotCloneWaitTimeout = 0
			t.Cleanup(func() { snapshotCloneWaitTimeout = originalTimeout })
			mock := &pveMock{
				t:                     t,
				status:                "stopped",
				nextID:                "106",
				cloneTaskRunningPolls: 1,
				cloneTaskPollFailures: tc.pollFailures,
				failCloneTask:         tc.failedTask,
			}
			p, _ := newTestProvisioner(t, mock, ProvisioningConfig{})
			_, err := p.Snapshot(context.Background(), lifecycleRef(105))
			if !errors.Is(err, ErrVerification) {
				t.Fatalf("interrupted clone wait must be terminal, got %v", err)
			}
			if tc.wantCloneDiscarded {
				assertCloneDiscarded(t, mock)
			} else {
				for _, call := range mock.mutations {
					if strings.Contains(call, "/qemu/106") {
						t.Errorf("failed clone task must not touch freed VMID: %s", call)
					}
				}
			}
			for _, call := range mock.mutations {
				if strings.Contains(call, "/qemu/105/template") ||
					strings.Contains(call, "/qemu/105/status/stop") ||
					strings.HasPrefix(call, "DELETE") && strings.Contains(call, "/qemu/105") {
					t.Errorf("original VM was mutated: %s", call)
				}
			}
		})
	}
}
