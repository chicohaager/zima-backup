package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chicohaager/zima-backup/internal/localfs"
	"github.com/chicohaager/zima-backup/internal/model"
	"github.com/chicohaager/zima-backup/internal/sshkey"
	"github.com/chicohaager/zima-backup/internal/store"
)

// resticBin is the binary build.sh places in the sysext; the tests run
// against it, not a mock, because the JSON shapes are what can break.
func resticBin(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("RESTIC_BIN"); p != "" {
		return p
	}
	p, _ := filepath.Abs("../../raw/usr/libexec/zbackup/restic")
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("restic binary missing at %s — run tools/fetch-restic.sh amd64 raw/usr/libexec/zbackup/restic (or set RESTIC_BIN)", p)
	}
	return p
}

func newRunner(t *testing.T) *Runner {
	t.Helper()
	dir := t.TempDir()
	return &Runner{Restic: resticBin(t), CacheDir: filepath.Join(dir, "cache"), Key: sshkey.Pair{Dir: filepath.Join(dir, "keys")}}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func sha(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func noProgress(float64, string) {}

func localJob(src, repo string) *model.Job {
	return &model.Job{ID: "job1", Name: "photos", Kind: model.KindBackup, Sources: []string{src},
		Target: model.Target{Type: model.TargetLocal, Path: repo}}
}

// Backup twice, keep-last 1, list, restore the first version of a file
// from the older snapshot before retention — the whole B2/B3 path.
func TestBackupRetentionListRestore(t *testing.T) {
	r := newRunner(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "a.txt"), "version one\n")
	writeFile(t, filepath.Join(src, "sub", "b.txt"), "b\n")
	original := sha(t, filepath.Join(src, "a.txt"))
	_ = os.Mkdir(filepath.Join(base, "target"), 0755) // the "mounted disk"
	job := localJob(src, filepath.Join(base, "target", "repo"))
	sec := store.Secrets{Passphrase: "correct horse"}
	ctx := context.Background()

	res := r.Run(ctx, job, sec, noProgress)
	if !res.Success || res.Code != model.CodeCompleted || res.SnapshotID == "" || res.Files != 2 {
		t.Fatalf("first backup: %+v", res)
	}
	first := res.SnapshotID
	if d := res.Detail; d == nil || d.Kind != model.DetailSnapshot || d.Snapshot != first[:8] ||
		d.Files != 2 || d.New != 2 || d.Changed != 0 || d.Bytes <= 0 || d.Note != "" {
		t.Fatalf("first backup detail: %+v", res.Detail)
	}

	writeFile(t, filepath.Join(src, "a.txt"), "version two\n")
	res = r.Run(ctx, job, sec, noProgress)
	if !res.Success || res.SnapshotID == first {
		t.Fatalf("second backup: %+v", res)
	}
	if d := res.Detail; d == nil || d.Kind != model.DetailSnapshot || d.Files != 2 || d.New != 0 || d.Changed != 1 {
		t.Fatalf("second backup detail: %+v", res.Detail)
	}
	snaps, err := r.Snapshots(ctx, job, sec)
	if err != nil || len(snaps) != 2 || snaps[0].ID == first {
		t.Fatalf("snapshots (newest first) = %+v, %v", snaps, err)
	}

	// browse the older snapshot
	nodes, err := r.List(ctx, job, sec, first, src)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, n := range nodes {
		names[n.Name] = n.Type
	}
	if names["a.txt"] != "file" || names["sub"] != "dir" || len(nodes) != 2 {
		t.Fatalf("listing of %s = %+v", src, nodes)
	}

	// restore the old a.txt into a separate folder and compare hashes
	dest := filepath.Join(base, "restored")
	res = r.Restore(first, []string{filepath.Join(src, "a.txt")}, dest)(ctx, job, sec, noProgress)
	if !res.Success || res.Code != model.CodeRestored {
		t.Fatalf("restore: %+v", res)
	}
	if d := res.Detail; d == nil || d.Kind != model.DetailRestored || d.Snapshot != first[:8] || d.Target != dest || d.Files != res.Files || d.Bytes != res.Bytes {
		t.Fatalf("restore detail: %+v", res.Detail)
	}
	restored := filepath.Join(dest, src, "a.txt")
	if sha(t, restored) != original {
		t.Fatalf("restored file differs from the original version")
	}

	// retention: keep the last one only
	job.Retention = model.Retention{KeepLast: 1}
	res = r.Run(ctx, job, sec, noProgress)
	if !res.Success {
		t.Fatalf("third backup: %+v", res)
	}
	snaps, _ = r.Snapshots(ctx, job, sec)
	if len(snaps) != 1 {
		t.Fatalf("retention keep-last 1 left %d snapshots", len(snaps))
	}

	res = r.Check()(ctx, job, sec, noProgress)
	if !res.Success || res.Code != model.CodeCheckOK || res.Detail == nil || res.Detail.Kind != model.DetailCheckOK {
		t.Fatalf("check: %+v", res)
	}
}

// An empty folder is a run worth naming, not a green "0 files"; the
// detail says so too, so the translated line does not read like success.
func TestEmptyFolderDetail(t *testing.T) {
	r := newRunner(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.Mkdir(filepath.Join(base, "target"), 0755)
	res := r.Run(context.Background(), localJob(src, filepath.Join(base, "target", "repo")), store.Secrets{Passphrase: "pw"}, noProgress)
	if !res.Success || res.Code != model.CodeEmpty || res.Detail == nil || res.Detail.Kind != model.DetailBackupEmpty || res.Detail.Snapshot != short(res.SnapshotID) {
		t.Fatalf("empty folder: %+v detail %+v", res, res.Detail)
	}
}

// restic exits 3 when it could not read some source files, and writes the
// snapshot all the same (measured on 0.19.1). Before 0.3.2 this run read
// "target_auth" — the "permission denied" of the file matched the auth
// pattern — while a snapshot sat in the repository.
func TestUnreadableSourceFileIsIncomplete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 file; the case needs an unprivileged user")
	}
	r := newRunner(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "readable.txt"), "fine")
	locked := filepath.Join(src, "locked.txt")
	writeFile(t, locked, "nope")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0644) })
	_ = os.Mkdir(filepath.Join(base, "target"), 0755)
	job := localJob(src, filepath.Join(base, "target", "repo"))
	sec := store.Secrets{Passphrase: "pw"}
	res := r.Run(context.Background(), job, sec, noProgress)
	if res.Success || res.Code != model.CodeIncomplete || res.SnapshotID == "" {
		t.Fatalf("unreadable file: want incomplete with a snapshot id, got %+v", res)
	}
	d := res.Detail
	if d == nil || d.Kind != model.DetailSnapshot || d.NoteKind != model.NoteUnreadable || d.Errors != 1 || !strings.Contains(d.Note, "locked.txt") {
		t.Fatalf("detail does not name the unreadable file: %+v", d)
	}
	snaps, err := r.Snapshots(context.Background(), job, sec)
	if err != nil || len(snaps) != 1 || snaps[0].ID != res.SnapshotID {
		t.Fatalf("the snapshot restic wrote: %+v, %v", snaps, err)
	}
}

// An incomplete run must not prune: with keep-last 1, retention after it
// would drop the only snapshot that still holds the file restic could not
// read this time — the last good copy.
func TestIncompleteRunKeepsOlderSnapshots(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 file; the case needs an unprivileged user")
	}
	r := newRunner(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "readable.txt"), "fine")
	precious := filepath.Join(src, "precious.txt")
	writeFile(t, precious, "the only copy")
	_ = os.Mkdir(filepath.Join(base, "target"), 0755)
	job := localJob(src, filepath.Join(base, "target", "repo"))
	job.Retention = model.Retention{KeepLast: 1}
	sec := store.Secrets{Passphrase: "pw"}
	good := r.Run(context.Background(), job, sec, noProgress)
	if !good.Success {
		t.Fatalf("first run: %+v", good)
	}
	if err := os.Chmod(precious, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(precious, 0644) })
	res := r.Run(context.Background(), job, sec, noProgress)
	if res.Code != model.CodeIncomplete {
		t.Fatalf("second run: want incomplete, got %+v", res)
	}
	if !strings.Contains(res.Message, "retention skipped") {
		t.Errorf("message does not say retention was skipped: %q", res.Message)
	}
	snaps, err := r.Snapshots(context.Background(), job, sec)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, s := range snaps {
		ids[s.ID] = true
	}
	if !ids[good.SnapshotID] || !ids[res.SnapshotID] {
		t.Fatalf("the complete snapshot %s must survive the incomplete run %s; repository holds %d: %v",
			short(good.SnapshotID), short(res.SnapshotID), len(snaps), ids)
	}
}

func TestSourceErrorsCountsAndQuotes(t *testing.T) {
	line := func(p string) string {
		return `{"message_type":"error","error":{"message":"open ` + p + `: permission denied"},"during":"archival","item":"` + p + `"}`
	}
	stderr := strings.Join([]string{line("/a"), line("/b"), line("/c"), line("/d"),
		`{"message_type":"exit_error","code":3,"message":"Warning: at least one source file could not be read"}`}, "\n")
	n, first := sourceErrors(stderr)
	if n != 4 || !strings.Contains(first, "/a") || !strings.Contains(first, "/c") || strings.Contains(first, "/d") || !strings.Contains(first, "1 more") {
		t.Fatalf("sourceErrors: n=%d first=%q", n, first)
	}
}

func TestWrongPassphraseIsNamed(t *testing.T) {
	r := newRunner(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "a.txt"), "x")
	job := localJob(src, filepath.Join(base, "repo"))
	if res := r.Run(context.Background(), job, store.Secrets{Passphrase: "one"}, noProgress); !res.Success {
		t.Fatalf("setup backup: %+v", res)
	}
	res := r.Run(context.Background(), job, store.Secrets{Passphrase: "two"}, noProgress)
	if res.Success || res.Code != model.CodePassphraseWrong {
		t.Fatalf("wrong passphrase: %+v", res)
	}
	if _, err := r.Snapshots(context.Background(), job, store.Secrets{}); err == nil {
		t.Fatal("missing passphrase must be an error")
	}
}

// B4: an unmounted disk must not become a backup into the mount point's
// parent — the run fails with target_unavailable and touches nothing.
func TestMissingTargetDiskIsReported(t *testing.T) {
	r := newRunner(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "a.txt"), "x")
	localfs.ContainerMounts = []string{localfs.MountPointOf(base)} // the temp fs plays /media
	defer func() { localfs.ContainerMounts = nil }()
	job := localJob(src, filepath.Join(base, "not-mounted", "backup"))
	res := r.Run(context.Background(), job, store.Secrets{Passphrase: "pw"}, noProgress)
	if res.Success || res.Code != model.CodeTargetUnavailable {
		t.Fatalf("expected target_unavailable, got %+v", res)
	}
	if _, err := os.Stat(filepath.Join(base, "not-mounted")); !os.IsNotExist(err) {
		t.Fatal("runner created the missing mount point")
	}
}

func TestSharedRepositoryKeepsJobsApart(t *testing.T) {
	r := newRunner(t)
	base := t.TempDir()
	srcA, srcB := filepath.Join(base, "a"), filepath.Join(base, "b")
	writeFile(t, filepath.Join(srcA, "a.txt"), "a")
	writeFile(t, filepath.Join(srcB, "b.txt"), "b")
	repo := filepath.Join(base, "repo")
	sec := store.Secrets{Passphrase: "pw"}
	jobA := &model.Job{ID: "A", Kind: model.KindBackup, Sources: []string{srcA}, Target: model.Target{Type: model.TargetLocal, Path: repo}}
	jobB := &model.Job{ID: "B", Kind: model.KindBackup, Sources: []string{srcB}, Target: model.Target{Type: model.TargetLocal, Path: repo}}
	for _, j := range []*model.Job{jobA, jobB, jobA} {
		if res := r.Run(context.Background(), j, sec, noProgress); !res.Success {
			t.Fatalf("backup %s: %+v", j.ID, res)
		}
	}
	a, _ := r.Snapshots(context.Background(), jobA, sec)
	b, _ := r.Snapshots(context.Background(), jobB, sec)
	if len(a) != 2 || len(b) != 1 {
		t.Fatalf("tags do not separate the jobs: A=%d B=%d", len(a), len(b))
	}
}

func TestCancelStopsRestic(t *testing.T) {
	r := newRunner(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	for i := 0; i < 200; i++ {
		writeFile(t, filepath.Join(src, "f", string(rune('a'+i%26)), "file"+string(rune('a'+i%26))+".txt"), "payload")
	}
	job := localJob(src, filepath.Join(base, "repo"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := r.Run(ctx, job, store.Secrets{Passphrase: "pw"}, noProgress)
	if res.Success || res.Code != model.CodeCancelled {
		t.Fatalf("cancelled run: %+v", res)
	}
}

func TestEnvNeverPutsSecretsInArgs(t *testing.T) {
	r := newRunner(t)
	job := &model.Job{ID: "x", Kind: model.KindBackup, Target: model.Target{Type: model.TargetS3, Host: "s3.example", Bucket: "b", Path: "p", User: "AKIA"}}
	env, opts, err := r.env(job, store.Secrets{Passphrase: "pass-phrase", TargetSecret: "s3-secret"})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range opts {
		if o == "pass-phrase" || o == "s3-secret" {
			t.Fatalf("secret in argv: %v", opts)
		}
	}
	joined := ""
	for _, e := range env {
		joined += e + "\n"
	}
	for _, want := range []string{"RESTIC_PASSWORD=pass-phrase", "AWS_SECRET_ACCESS_KEY=s3-secret", "RESTIC_REPOSITORY=s3:https://s3.example/b/p"} {
		if !contains(joined, want) {
			t.Errorf("env lacks %s", want)
		}
	}
	sftp := &model.Job{ID: "y", Kind: model.KindBackup, Target: model.Target{Type: model.TargetSFTP, Host: "box", Port: 2222, User: "backup", Path: "/srv/repo"}}
	env, opts, _ = r.env(sftp, store.Secrets{Passphrase: "p"})
	if !contains(join(env), "RESTIC_REPOSITORY=sftp://backup@box:2222//srv/repo") || len(opts) != 2 || opts[0] != "-o" {
		t.Errorf("sftp env/opts (absolute path needs the double slash): %v %v", env[len(env)-3:], opts)
	}
	sftp.Target.Path = "backups/repo" // relative to the remote home
	env, _, _ = r.env(sftp, store.Secrets{Passphrase: "p"})
	if !contains(join(env), "RESTIC_REPOSITORY=sftp://backup@box:2222/backups/repo") {
		t.Errorf("sftp relative path: %v", env[len(env)-3:])
	}
}

func contains(s, sub string) bool { return len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0) }
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
func join(env []string) string {
	out := ""
	for _, e := range env {
		out += e + "\n"
	}
	return out
}

// stderr as restic 0.19.1 printed it on ZimaOS 1.7.1 when restoring onto an
// exFAT USB disk (measured) versus a real failure.
func TestAttributeErrorsOnlyCoverOwnership(t *testing.T) {
	exfat := []byte(`{"message_type":"error","error":{"message":"lchown /media/sda/x/DATA: operation not permitted"},"during":"restore","item":"/DATA"}
{"message_type":"exit_error","code":1,"message":"Fatal: There were 1 errors"}
`)
	if n, only := attributeErrors(exfat); n != 1 || !only {
		t.Fatalf("exfat stderr: n=%d only=%v", n, only)
	}
	real := []byte(`{"message_type":"error","error":{"message":"lchown /media/sda/x: operation not permitted"},"during":"restore","item":"/x"}
{"message_type":"error","error":{"message":"open /media/sda/x/f: no space left on device"},"during":"restore","item":"/x/f"}
`)
	if _, only := attributeErrors(real); only {
		t.Fatal("a real error hid behind an ownership error")
	}
	if n, only := attributeErrors(nil); n != 0 || only {
		t.Fatal("no errors must not count as attribute errors")
	}
}

func TestCloudTargetUsesZimaOSRcloneConfig(t *testing.T) {
	r := newRunner(t)
	r.Rclone = "/usr/bin/rclone"
	job := &model.Job{ID: "c", Kind: model.KindBackup, Target: model.Target{Type: model.TargetCloud, Remote: "google_drive_252f21c18474", Path: "/Backups/"}}
	env, opts, err := r.env(job, store.Secrets{Passphrase: "p"})
	if err != nil {
		t.Fatal(err)
	}
	joined := join(env)
	if !contains(joined, "RESTIC_REPOSITORY=rclone:google_drive_252f21c18474:Backups") || !contains(joined, "RCLONE_CONFIG=/var/lib/casaos/rclone.conf") {
		t.Fatalf("cloud env: %v", env[len(env)-3:])
	}
	if o := strings.Join(opts, " "); !contains(o, "rclone.connections=8") || !contains(o, "rclone.program=/usr/bin/rclone") {
		t.Fatalf("cloud opts: %v", opts)
	}
}

func TestRateMeterUsesRecentWindow(t *testing.T) {
	var m rateMeter
	if got := m.update(0, 0); got != 0 {
		t.Fatalf("first sample must not divide by zero: %d", got)
	}
	m.update(1000, 1)
	if got := m.update(3000, 2); got != 1500 { // (3000-0)/(2-0)
		t.Fatalf("rate over 2 s = %d", got)
	}
	for s := 3; s <= 20; s++ {
		m.update(int64(3000+(s-2)*100), float64(s)) // slows to 100 B/s
	}
	if got := m.update(4900, 21); got < 90 || got > 110 {
		t.Fatalf("recent rate = %d, want ~100 (old fast samples must drop out)", got)
	}
}

// A restic killed mid-run (what Cancel does) leaves its lock file behind,
// and restic never removes it by itself: measured on a box, every later
// forget --prune ended with "repository is already locked" and the card
// still said completed. The run must clear it.
func TestLeftoverLockIsClearedBeforeRetention(t *testing.T) {
	r := newRunner(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "a.txt"), "a\n")
	repo := filepath.Join(base, "repo")
	job := localJob(src, repo)
	job.Retention = model.Retention{KeepLast: 1}
	sec := store.Secrets{Passphrase: "pw"}
	if res := r.Run(context.Background(), job, sec, noProgress); !res.Success {
		t.Fatalf("first backup: %+v", res)
	}

	// plant the lock: restic takes it before reading stdin, then blocks on
	// a pipe nobody writes to; SIGKILL leaves the lock file in the repository
	cmd := exec.Command(r.Restic, "backup", "--stdin", "--stdin-filename", "x", "--quiet")
	cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+repo, "RESTIC_PASSWORD=pw", "RESTIC_CACHE_DIR="+r.CacheDir)
	stdin, _ := cmd.StdinPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	locks := filepath.Join(repo, "locks")
	deadline := time.Now().Add(15 * time.Second)
	// wait for the finished lock file: restic's local backend writes
	// "<id>-tmp-<n>" first and renames it — killing restic in that window
	// leaves a temp file that is not a lock, and the test would measure
	// its own timing (seen as 1 leftover in ~12 runs)
	planted := func() bool {
		entries, _ := os.ReadDir(locks)
		for _, e := range entries {
			if !strings.Contains(e.Name(), "-tmp-") {
				return true
			}
		}
		return false
	}
	for !planted() {

		if time.Now().After(deadline) {
			t.Fatal("restic took no lock within 15 s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	stdin.Close()
	if entries, _ := os.ReadDir(locks); len(entries) != 1 {
		t.Fatalf("positive control: %d lock files after the kill, want 1", len(entries))
	}

	res := r.Run(context.Background(), job, sec, noProgress)
	if !res.Success || strings.Contains(res.Message, "retention failed") || strings.Contains(res.Message, "locked") {
		t.Fatalf("run after a leftover lock: %+v", res)
	}
	if entries, _ := os.ReadDir(locks); len(entries) != 0 {
		// restic writes its lock encrypted, so the name is all we can show;
		// the run's own result and the planted pid say who left it
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("%d lock files left after the run (%v); planted pid %d, run result %+v", len(entries), names, cmd.Process.Pid, res)
	}
	if res := r.Check()(context.Background(), job, sec, noProgress); res.Code != model.CodeCheckOK {
		t.Fatalf("check after a leftover lock: %+v", res)
	}
}

func TestIncludePatternEscapesGlobCharacters(t *testing.T) {
	cases := map[string]string{
		"/DATA/plain.txt":      "/DATA/plain.txt",
		"/DATA/a[1].txt":       `/DATA/a\[1\].txt`,
		"/DATA/b*.txt":         `/DATA/b\*.txt`,
		"/DATA/what?.txt":      `/DATA/what\?.txt`,
		`/DATA/back\slash.txt`: `/DATA/back\\slash.txt`,
		"/DATA/sub dir":        "/DATA/sub dir",
	}
	for in, want := range cases {
		if got := includePattern(in); got != want {
			t.Errorf("includePattern(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRestoreOfBracketedName is the end-to-end half: a file whose name is
// a glob pattern comes back by its literal path (0.19.1 without escaping:
// nothing restored).
func TestRestoreOfBracketedName(t *testing.T) {
	r := newRunner(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "a[1].txt"), "one\n")
	writeFile(t, filepath.Join(src, "plain.txt"), "two\n")
	repo := filepath.Join(base, "repo")
	job := localJob(src, repo)
	sec := store.Secrets{Passphrase: "pw"}
	if res := r.Run(context.Background(), job, sec, noProgress); !res.Success {
		t.Fatalf("backup: %+v", res)
	}
	snaps, err := r.Snapshots(context.Background(), job, sec)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots: %v %d", err, len(snaps))
	}
	out := filepath.Join(base, "out")
	res := r.Restore(snaps[0].ID, []string{filepath.Join(src, "a[1].txt")}, out)(context.Background(), job, sec, noProgress)
	// restic counts the directories it creates as restored files, so the
	// byte count is the witness: "one\n" and nothing else
	if !res.Success || res.Bytes != 4 {
		t.Fatalf("restore: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(out, src, "a[1].txt")); err != nil {
		t.Fatalf("restored file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, src, "plain.txt")); err == nil {
		t.Fatalf("plain.txt was restored although only a[1].txt was ticked")
	}
}

// A job made for a repository another job wrote (ZimaOS reinstalled: the module's folder is
// gone, the new job has a new id) sees that job's snapshots while it has none of its own;
// once it has its own, only those (issue #8: "no option to restore from storage").
func TestNewJobOnAnExistingRepositoryListsItsSnapshots(t *testing.T) {
	r := newRunner(t)
	base := t.TempDir()
	src := filepath.Join(base, "src")
	writeFile(t, filepath.Join(src, "a.txt"), "old box\n")
	repo := filepath.Join(base, "target", "repo")
	_ = os.MkdirAll(filepath.Dir(repo), 0755)
	sec := store.Secrets{Passphrase: "pw"}
	old := localJob(src, repo)
	res := r.Run(context.Background(), old, sec, noProgress)
	if !res.Success {
		t.Fatalf("old job: %+v", res)
	}
	fresh := localJob(src, repo)
	fresh.ID = "job2"
	snaps, err := r.Snapshots(context.Background(), fresh, sec)
	if err != nil || len(snaps) != 1 || snaps[0].ID != res.SnapshotID {
		t.Fatalf("new job on the old repository: %+v, %v (want %s)", snaps, err, res.SnapshotID)
	}
	own := r.Run(context.Background(), fresh, sec, noProgress)
	if !own.Success {
		t.Fatalf("new job's own run: %+v", own)
	}
	snaps, err = r.Snapshots(context.Background(), fresh, sec)
	if err != nil || len(snaps) != 1 || snaps[0].ID != own.SnapshotID {
		t.Fatalf("with a snapshot of its own the job lists only that: %+v, %v", snaps, err)
	}
}
