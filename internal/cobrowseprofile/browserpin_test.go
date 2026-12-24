package cobrowseprofile

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nodevault"
	"gopkg.in/yaml.v3"
)

const (
	bpPIN    = "482916"
	bpOwner  = "owner-a"
	bpCookie = "session=browser-pin-cookie-sentinel"
)

func init() {
	// Cheap Argon2id for tests; the parameters are recorded per store.
	newBrowserPINParams = func() nodevault.KDFParams {
		return nodevault.KDFParams{Time: 1, Memory: 64, Threads: 1, KeyLen: 32}
	}
}

func share(b byte) []byte { return bytes.Repeat([]byte{b}, ShareLen) }

func newBPStore(t *testing.T) *BrowserPINStore {
	t.Helper()
	return OpenBrowserPINStore(t.TempDir())
}

func enrolledProfile(t *testing.T, st *BrowserPINStore, profile string) {
	t.Helper()
	if err := st.Enroll(bpOwner, bpPIN, share(1)); err != nil {
		t.Fatalf("Enroll: %v", err)
	}
	if err := st.CreateProfileKey(bpOwner, profile, bpPIN, share(1)); err != nil {
		t.Fatalf("CreateProfileKey: %v", err)
	}
}

func persistCookie(t *testing.T, h *Handle) {
	t.Helper()
	work := t.TempDir()
	writeCookie(t, work, "Default/Cookies", bpCookie)
	if err := h.Persist(work); err != nil {
		t.Fatalf("Persist: %v", err)
	}
}

func materialize(t *testing.T, h *Handle) (string, error) {
	t.Helper()
	dst := t.TempDir()
	return dst, h.Materialize(dst)
}

func TestBrowserPINRoundTrip(t *testing.T) {
	st := newBPStore(t)
	enrolledProfile(t, st, "work")
	h, err := st.OpenProfile(bpOwner, "work", bpPIN, share(1))
	if err != nil {
		t.Fatalf("OpenProfile: %v", err)
	}
	persistCookie(t, h)
	h.Close()

	blob, err := os.ReadFile(storePathIn(st.blobDir(bpOwner), "work"))
	if err != nil {
		t.Fatalf("read blob: %v", err)
	}
	if bytes.Contains(blob, []byte(bpCookie)) {
		t.Fatal("plaintext cookie in sealed blob")
	}

	h, err = st.OpenProfile(bpOwner, "work", bpPIN, share(1))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer h.Close()
	dst, err := materialize(t, h)
	if err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "Default/Cookies"))
	if err != nil || string(got) != bpCookie {
		t.Fatalf("restored cookie = %q, %v", got, err)
	}
}

func TestBrowserPINFailsClosed(t *testing.T) {
	st := newBPStore(t)
	enrolledProfile(t, st, "work")
	if err := st.CreateProfileKey(bpOwner, "other", bpPIN, share(1)); err != nil {
		t.Fatal(err)
	}
	if err := st.Enroll("owner-b", bpPIN, share(1)); err != nil {
		t.Fatal(err)
	}
	h, err := st.OpenProfile(bpOwner, "work", bpPIN, share(1))
	if err != nil {
		t.Fatal(err)
	}
	persistCookie(t, h)
	h.Close()

	blobPath := storePathIn(st.blobDir(bpOwner), "work")

	t.Run("wrong pin", func(t *testing.T) {
		if _, err := st.OpenProfile(bpOwner, "work", "000000", share(1)); !errors.Is(err, ErrBrowserPINWrong) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("wrong share", func(t *testing.T) {
		if _, err := st.OpenProfile(bpOwner, "work", bpPIN, share(2)); !errors.Is(err, ErrBrowserPINWrong) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("swapped profile name", func(t *testing.T) {
		// The "other" key cannot open the "work" blob: copy the blob over.
		data, _ := os.ReadFile(blobPath)
		if err := os.WriteFile(storePathIn(st.blobDir(bpOwner), "other"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		h, err := st.OpenProfile(bpOwner, "other", bpPIN, share(1))
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		dst, err := materialize(t, h)
		if err == nil {
			t.Fatal("swapped blob opened")
		}
		assertEmptyDir(t, dst)
	})
	t.Run("swapped wrap between profiles", func(t *testing.T) {
		kf, _ := st.readKeys(bpOwner)
		kf.Profiles["work"], kf.Profiles["other"] = kf.Profiles["other"], kf.Profiles["work"]
		withKeys(t, st, bpOwner, kf, func() {
			if _, err := st.OpenProfile(bpOwner, "work", bpPIN, share(1)); err == nil {
				t.Fatal("swapped wrap opened")
			}
		})
	})
	t.Run("swapped owner", func(t *testing.T) {
		kfA, _ := st.readKeys(bpOwner)
		kfB, _ := st.readKeys("owner-b")
		kfB.Profiles["work"] = kfA.Profiles["work"]
		withKeys(t, st, "owner-b", kfB, func() {
			if _, err := st.OpenProfile("owner-b", "work", bpPIN, share(1)); err == nil {
				t.Fatal("wrap from another owner opened")
			}
		})
	})
	t.Run("modified wrap", func(t *testing.T) {
		kf, _ := st.readKeys(bpOwner)
		box := kf.Profiles["work"]
		raw, _ := unb64(box.Sealed)
		raw[0] ^= 1
		box.Sealed = b64(raw)
		kf.Profiles["work"] = box
		withKeys(t, st, bpOwner, kf, func() {
			if _, err := st.OpenProfile(bpOwner, "work", bpPIN, share(1)); err == nil {
				t.Fatal("modified wrap opened")
			}
		})
	})
	t.Run("modified blob", func(t *testing.T) {
		data, _ := os.ReadFile(blobPath)
		mod := append([]byte(nil), data...)
		mod[len(mod)-1] ^= 1
		if err := os.WriteFile(blobPath, mod, 0o600); err != nil {
			t.Fatal(err)
		}
		defer os.WriteFile(blobPath, data, 0o600)
		h, err := st.OpenProfile(bpOwner, "work", bpPIN, share(1))
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		dst, err := materialize(t, h)
		if err == nil {
			t.Fatal("modified blob opened")
		}
		assertEmptyDir(t, dst)
	})
	// Lockout would otherwise refuse the last check; reset it, then prove the
	// right inputs still open after every refusal.
	lo, _ := st.Lockout(bpOwner)
	if err := lo.Reset(); err != nil {
		t.Fatal(err)
	}
	h, err = st.OpenProfile(bpOwner, "work", bpPIN, share(1))
	if err != nil {
		t.Fatalf("right inputs refused after failures: %v", err)
	}
	h.Close()
}

func withKeys(t *testing.T, st *BrowserPINStore, owner string, kf keysFile, fn func()) {
	t.Helper()
	orig, err := os.ReadFile(st.keysPath(owner))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := yaml.Marshal(kf)
	if err := os.WriteFile(st.keysPath(owner), data, 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.WriteFile(st.keysPath(owner), orig, 0o600)
	fn()
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("plaintext written on failure: %d entries", len(entries))
	}
}

func TestBrowserPINLockoutSeparateFromMaster(t *testing.T) {
	_, base := testVault(t)
	masterState := filepath.Join(base, "vault", "state.yaml")
	before, beforeErr := os.ReadFile(masterState)

	st := OpenBrowserPINStore(base)
	owner := "lockout-" + strings.ToLower(strings.ReplaceAll(t.Name(), "_", "-"))[:20]
	if err := st.Enroll(owner, bpPIN, share(1)); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProfileKey(owner, "work", bpPIN, share(1)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := st.OpenProfile(owner, "work", "111111", share(1)); !errors.Is(err, ErrBrowserPINWrong) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if _, err := st.OpenProfile(owner, "work", bpPIN, share(1)); !nodevault.IsLockedOut(err) {
		t.Fatalf("after five failures err = %v, want lockout", err)
	}
	lo, _ := st.Lockout(owner)
	if s := lo.Status(); s.FailedAttempts != 5 || !s.LockedOut {
		t.Fatalf("browser PIN lockout = %+v", s)
	}
	after, afterErr := os.ReadFile(masterState)
	if !bytes.Equal(before, after) || (beforeErr == nil) != (afterErr == nil) {
		t.Fatal("master vault lockout state changed")
	}
}

func TestBrowserPINSuccessDoesNotCountAsFailure(t *testing.T) {
	st := newBPStore(t)
	enrolledProfile(t, st, "work")
	for i := 0; i < 4; i++ {
		_, _ = st.OpenProfile(bpOwner, "work", "999999", share(1))
	}
	// The fifth attempt is correct: its precounted failure must be removed and
	// the lockout window it started undone.
	h, err := st.OpenProfile(bpOwner, "work", bpPIN, share(1))
	if err != nil {
		t.Fatalf("correct fifth attempt: %v", err)
	}
	h.Close()
	lo, _ := st.Lockout(bpOwner)
	if s := lo.Status(); s.FailedAttempts != 4 || s.LockedOut {
		t.Fatalf("lockout after success = %+v", s)
	}
}

func TestBrowserPINAttemptCountedBeforeKDF(t *testing.T) {
	st := newBPStore(t)
	enrolledProfile(t, st, "work")
	lo, _ := st.Lockout(bpOwner)
	var seen int
	err := lo.AttemptPrecounted(func() bool {
		seen = lo.Status().FailedAttempts
		return false
	})
	if !errors.Is(err, nodevault.ErrWrongPIN) || seen != 1 {
		t.Fatalf("err=%v, failures visible during check=%d", err, seen)
	}
}

func TestBrowserPINShareNotOnDisk(t *testing.T) {
	base := t.TempDir()
	st := OpenBrowserPINStore(base)
	s := share(0xA7)
	if err := st.Enroll(bpOwner, bpPIN, s); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProfileKey(bpOwner, "work", bpPIN, s); err != nil {
		t.Fatal(err)
	}
	h, err := st.OpenProfile(bpOwner, "work", bpPIN, s)
	if err != nil {
		t.Fatal(err)
	}
	persistCookie(t, h)
	h.Close()

	// With everything on disk except S, the KEK cannot be formed: the only
	// candidate inputs that disk offers do not satisfy the verifier.
	kf, err := st.readKeys(bpOwner)
	if err != nil {
		t.Fatal(err)
	}
	pepper, _ := nodevault.LoadPepperFile(st.pepperPath())
	salt, _ := unb64(kf.Salt)
	var diskBytes [][]byte
	err = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, needle := range [][]byte{s, []byte(bpPIN), []byte(b64(s))} {
			if bytes.Contains(data, needle) {
				t.Errorf("%s contains a secret input", filepath.Base(p))
			}
		}
		diskBytes = append(diskBytes, data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	candidates := [][]byte{make([]byte, ShareLen), pepper}
	for _, d := range diskBytes {
		if len(d) >= ShareLen {
			candidates = append(candidates, d[:ShareLen])
		}
	}
	for _, c := range candidates {
		kek, err := deriveBrowserKEK(bpPIN, c, pepper, salt, kf.KDF)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := openBox(kek, kf.Verifier, verifierAAD(bpOwner)); err == nil {
			t.Fatal("KEK formed from on-disk material without S")
		}
	}
}

func TestBrowserPINPolicy(t *testing.T) {
	if err := validateBrowserPIN("123456"); err != nil {
		t.Fatalf("6-digit PIN refused: %v", err)
	}
	if err := validateBrowserPIN("long passphrase"); err != nil {
		t.Fatalf("passphrase refused: %v", err)
	}
	for _, bad := range []string{"", "12345", "abc"} {
		if !errors.Is(validateBrowserPIN(bad), ErrBrowserPINPolicy) {
			t.Fatalf("%q accepted", bad)
		}
	}
	st := newBPStore(t)
	if err := st.Enroll(bpOwner, "123456", share(3)); err != nil {
		t.Fatalf("6-digit PIN enroll: %v", err)
	}
	// The master vault still refuses a 6-digit PIN for its at-rest surfaces.
	if !errors.Is(nodevault.ValidateAtRest("123456", nodevault.DefaultPolicy()), nodevault.ErrWeakSecret) {
		t.Fatal("master at-rest rule accepted a 6-digit PIN")
	}
	if _, err := nodevault.Open(t.TempDir()).UnlockAtRest("123456", nodevault.DefaultPolicy()); !errors.Is(err, nodevault.ErrWeakSecret) {
		t.Fatalf("UnlockAtRest(6 digits) = %v", err)
	}
}

func TestBrowserPINEnrollAndChange(t *testing.T) {
	st := newBPStore(t)
	if st.Enrolled(bpOwner) {
		t.Fatal("enrolled before Enroll")
	}
	enrolledProfile(t, st, "work")
	if !st.Enrolled(bpOwner) {
		t.Fatal("not enrolled after Enroll")
	}
	if err := st.Enroll(bpOwner, "654321", share(1)); !errors.Is(err, ErrBrowserPINEnrolled) {
		t.Fatalf("second Enroll = %v", err)
	}
	if err := st.CreateProfileKey(bpOwner, "work", bpPIN, share(1)); !errors.Is(err, ErrProfileKeyExists) {
		t.Fatalf("second CreateProfileKey = %v", err)
	}
	h, err := st.OpenProfile(bpOwner, "work", bpPIN, share(1))
	if err != nil {
		t.Fatal(err)
	}
	persistCookie(t, h)
	h.Close()

	if err := st.ChangePIN(bpOwner, bpPIN, "73519824", share(1)); err != nil {
		t.Fatalf("ChangePIN: %v", err)
	}
	if _, err := st.OpenProfile(bpOwner, "work", bpPIN, share(1)); !errors.Is(err, ErrBrowserPINWrong) {
		t.Fatalf("old PIN after change = %v", err)
	}
	h, err = st.OpenProfile(bpOwner, "work", "73519824", share(1))
	if err != nil {
		t.Fatalf("new PIN: %v", err)
	}
	dst, err := materialize(t, h)
	h.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dst, "Default/Cookies")); string(got) != bpCookie {
		t.Fatalf("cookie after ChangePIN = %q", got)
	}
}

func TestBrowserPINForgetAndList(t *testing.T) {
	st := newBPStore(t)
	enrolledProfile(t, st, "work")
	if err := st.CreateProfileKey(bpOwner, "home", bpPIN, share(1)); err != nil {
		t.Fatal(err)
	}
	h, err := st.OpenProfile(bpOwner, "work", bpPIN, share(1))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Forget(bpOwner, "work"); !errors.Is(err, ErrProfileBusy) {
		t.Fatalf("Forget while open = %v", err)
	}
	persistCookie(t, h)
	h.Close()

	list, err := st.ListProfiles(bpOwner)
	if err != nil || len(list) != 2 || list[0].Name != "home" || list[1].Name != "work" {
		t.Fatalf("ListProfiles = %+v, %v", list, err)
	}
	if !list[0].LastSealed.IsZero() || list[1].LastSealed.IsZero() {
		t.Fatalf("LastSealed = %+v", list)
	}

	if err := st.Forget(bpOwner, "work"); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if _, err := os.Stat(storePathIn(st.blobDir(bpOwner), "work")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("blob kept after Forget")
	}
	if _, err := st.OpenProfile(bpOwner, "work", bpPIN, share(1)); !errors.Is(err, ErrNoProfileKey) {
		t.Fatalf("open after Forget = %v", err)
	}
	if list, _ := st.ListProfiles("nobody"); len(list) != 0 {
		t.Fatalf("unenrolled owner list = %+v", list)
	}
}

func TestBrowserPINValidatesNames(t *testing.T) {
	st := newBPStore(t)
	for _, owner := range []string{"", "../x", "Owner", strings.Repeat("a", 65)} {
		if err := st.Enroll(owner, bpPIN, share(1)); !errors.Is(err, ErrInvalidOwner) {
			t.Fatalf("Enroll(%q) = %v", owner, err)
		}
	}
	if err := st.CreateProfileKey(bpOwner, "../x", bpPIN, share(1)); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("bad profile = %v", err)
	}
	if _, err := os.Stat(filepath.Join(st.baseDir, browserPINDirName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("store created for invalid input")
	}
}

func TestBrowserPINMigrateFromMaster(t *testing.T) {
	v, base := testVault(t)
	profile := uniqueName(t)
	if len(profile) > 64 {
		profile = profile[:64]
	}
	old, err := OpenHandle(base, profile, testPIN, v)
	if err != nil {
		t.Fatal(err)
	}
	persistCookie(t, old)
	old.Close()
	oldBlob := storePath(base, profile)

	st := OpenBrowserPINStore(base)
	owner := "migrate-owner"
	if err := st.Enroll(owner, bpPIN, share(4)); err != nil {
		t.Fatal(err)
	}
	if err := st.MigrateFromMaster(owner, profile, testPIN, bpPIN, share(4)); err != nil {
		t.Fatalf("MigrateFromMaster: %v", err)
	}
	if _, err := os.Stat(oldBlob); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("master-sealed blob kept after migration")
	}
	h, err := st.OpenProfile(owner, profile, bpPIN, share(4))
	if err != nil {
		t.Fatal(err)
	}
	dst, err := materialize(t, h)
	h.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dst, "Default/Cookies")); string(got) != bpCookie {
		t.Fatalf("migrated cookie = %q", got)
	}

	// The master secret alone no longer opens it: the master session cannot
	// unseal the new blob, and the master path finds nothing.
	sess, err := v.UnlockAtRest(testPIN, nodevault.DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Lock()
	newBlob, _ := os.ReadFile(storePathIn(st.blobDir(owner), profile))
	for _, ctx := range []string{contextPrefix + profile, blobContext(owner, profile)} {
		if _, err := sess.Unseal(ctx, newBlob); err == nil {
			t.Fatal("master session unsealed the migrated blob")
		}
	}
	mh, err := OpenHandle(base, profile, testPIN, v)
	if err != nil {
		t.Fatal(err)
	}
	mdst, err := materialize(t, mh)
	mh.Close()
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyDir(t, mdst)

	if err := st.MigrateFromMaster(owner, profile, testPIN, bpPIN, share(4)); !errors.Is(err, ErrNoMasterProfile) {
		t.Fatalf("second migration = %v", err)
	}
}

// TestBrowserPINErrorsCarryNoSecrets walks every error path with distinctive
// secrets and checks no error string contains the PIN, S or a derived KEK.
func TestBrowserPINErrorsCarryNoSecrets(t *testing.T) {
	const pin, wrongPIN, newPIN = "918273645", "564738291", "102938475"
	s := bytes.Repeat([]byte("Z"), ShareLen)
	wrongS := bytes.Repeat([]byte("Q"), ShareLen)
	st := newBPStore(t)
	if err := st.Enroll(bpOwner, pin, s); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProfileKey(bpOwner, "work", pin, s); err != nil {
		t.Fatal(err)
	}
	kf, _ := st.readKeys(bpOwner)
	pepper, _ := nodevault.LoadPepperFile(st.pepperPath())
	salt, _ := unb64(kf.Salt)
	kek, _ := deriveBrowserKEK(pin, s, pepper, salt, kf.KDF)

	errs := map[string]error{}
	errs["enroll again"] = st.Enroll(bpOwner, pin, s)
	errs["enroll short pin"] = st.Enroll("owner-c", "12345", s)
	errs["enroll short share"] = st.Enroll("owner-c", pin, s[:5])
	_, errs["open wrong pin"] = st.OpenProfile(bpOwner, "work", wrongPIN, s)
	_, errs["open wrong share"] = st.OpenProfile(bpOwner, "work", pin, wrongS)
	_, errs["open no key"] = st.OpenProfile(bpOwner, "none", pin, s)
	_, errs["open not enrolled"] = st.OpenProfile("owner-z", "work", pin, s)
	errs["create exists"] = st.CreateProfileKey(bpOwner, "work", pin, s)
	errs["change wrong pin"] = st.ChangePIN(bpOwner, wrongPIN, newPIN, s)
	errs["change bad new"] = st.ChangePIN(bpOwner, pin, "1", s)
	errs["migrate no master"] = st.MigrateFromMaster(bpOwner, "work", pin, pin, s)
	for i := 0; i < 5; i++ {
		_, _ = st.OpenProfile(bpOwner, "work", wrongPIN, s)
	}
	_, errs["open locked"] = st.OpenProfile(bpOwner, "work", pin, s)

	needles := []string{pin, wrongPIN, newPIN, string(s), string(wrongS), b64(s), string(kek), b64(kek)}
	for name, err := range errs {
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		for _, n := range needles {
			if strings.Contains(err.Error(), n) {
				t.Errorf("%s: error carries a secret: %v", name, err)
			}
		}
	}
}
