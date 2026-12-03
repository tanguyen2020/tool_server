package clone

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"serverdash/internal/store"
)

func TestPlanData(t *testing.T) {
	p := Plan{Data: []DataRef{
		{DataPath, "/srv/app/config/traefik.yml"},
		{DataPath, "/srv/app"},
		{DataPath, "/srv/application"}, // not inside /srv/app
		{DataVolume, "pgdata"},
		{DataPath, "/srv/app"},
	}}
	got := PlanData(p)
	want := []DataRef{{DataPath, "/srv/app"}, {DataPath, "/srv/application"}, {DataVolume, "pgdata"}}
	if !slices.Equal(got, want) {
		t.Fatalf("PlanData = %v, want %v", got, want)
	}
}

func TestValidData(t *testing.T) {
	s := Spec{Name: "api", Image: "nginx:1", Env: []EnvVar{}, Flags: []string{},
		Binds: []Bind{{Source: "/srv/app", Target: "/app"}, {Source: "/etc/localtime", Target: "/etc/localtime"}}, Volumes: []string{"pgdata"}}
	ok := []DataRef{{DataPath, "/srv/app"}, {DataVolume, "pgdata"}}
	if _, err := Script(store.Server{}, Plan{Specs: []Spec{s}, Data: ok}, "T"); err != nil {
		t.Fatalf("valid data refused: %v", err)
	}
	for _, d := range []DataRef{
		{DataPath, "/srv/other"},     // not mounted
		{DataPath, "/etc/localtime"}, // a system folder
		{DataPath, "/srv/app/"},      // not clean
		{DataPath, "srv/app"},        // relative
		{DataPath, "/"},
		{DataVolume, "other"}, // not used
		{DataVolume, "a;b"},   // invalid
		{"disk", "/srv/app"},  // unknown kind
	} {
		if _, err := Script(store.Server{}, Plan{Specs: []Spec{s}, Data: []DataRef{d}}, "T"); err == nil {
			t.Errorf("%v: expected an error", d)
		}
	}
}

func TestParseProbe(t *testing.T) {
	p, missing := parseProbe("@@size 12\n@@dir 755 1000 1000 /home/deployer/my dir\n@@dir  /home\n@@gzip\n@@gnu\n@@tmp /x\n")
	if missing || p.size != 12<<10 || !p.gzip || !p.gnu || len(p.above) != 1 || p.above[0] != (dirStat{"/home/deployer/my dir", "755", 1000, 1000}) {
		t.Fatalf("parseProbe = %+v, %v", p, missing)
	}
	if _, missing := parseProbe("@@missing\n"); !missing {
		t.Fatal("missing not seen")
	}
	if p, _ := parseProbe("@@size \n"); p.size != -1 {
		t.Fatalf("unknown size = %d", p.size)
	}
}

// TestDataCommands runs the commands of a copy with sh: probe the source, prepare the target, tar | tar, move into
// place, on folders standing for the two servers (the target's paths get another root).
func TestDataCommands(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs a POSIX sh")
	}
	root := t.TempDir()
	srcRoot, dstRoot := filepath.Join(root, "src"), filepath.Join(root, "dst")
	// A sudo that always refuses: the commands run as the test's user even where sudo needs no password (CI
	// runners), so the files stay the test's own and its temporary folder can be removed.
	bin := filepath.Join(root, "bin")
	_ = os.MkdirAll(bin, 0o755)
	_ = os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	env := append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	run := func(cmd string, stdin []byte) (string, string, error) {
		c := exec.Command(sh, "-c", cmd)
		c.Env = env
		if stdin != nil {
			c.Stdin = strings.NewReader(string(stdin))
		}
		var out, errb strings.Builder
		c.Stdout, c.Stderr = &out, &errb
		err := c.Run()
		return out.String(), errb.String(), err
	}
	// The source: a folder with a nested file and a mode of its own, a single file, in a folder of mode 750.
	app := filepath.Join(srcRoot, "home", "deployer", "agents", "api-gateway")
	_ = os.MkdirAll(filepath.Join(app, "consul", "data", "raft"), 0o755)
	_ = os.WriteFile(filepath.Join(app, "consul", "data", "raft", "raft.db"), []byte("raft"), 0o600)
	_ = os.WriteFile(filepath.Join(app, "traefik.yml"), []byte("entryPoints: {}\n"), 0o640)
	_ = os.Chmod(app, 0o750)

	for _, rel := range []string{"home/deployer/agents/api-gateway/consul/data", "home/deployer/agents/api-gateway/traefik.yml"} {
		src := DataRef{DataPath, srcRoot + "/" + rel}
		dst := DataRef{DataPath, dstRoot + "/" + rel}
		out, _, err := run(srcProbeCmd(src, "docker"), nil)
		if err != nil {
			t.Fatal(err)
		}
		sp, missing := parseProbe(out)
		if missing || len(sp.above) == 0 {
			t.Fatalf("%s: probe %q", rel, out)
		}
		sp.dir, sp.what = filepath.ToSlash(filepath.Dir(src.Name)), filepath.Base(src.Name)
		// The target's folders are the source's under another root.
		tsp := sp
		tsp.dir = strings.Replace(sp.dir, srcRoot, dstRoot, 1)
		tsp.above = nil
		for _, a := range sp.above {
			if strings.HasPrefix(a.path, srcRoot+"/") {
				a.path = strings.Replace(a.path, srcRoot, dstRoot, 1)
				tsp.above = append(tsp.above, a)
			}
		}
		out, _, err = run(dstPrepareCmd(dst, tsp, "docker"), nil)
		if err != nil {
			t.Fatalf("%s: prepare: %v\n%s", rel, err, out)
		}
		tp, _ := parseProbe(out)
		into := ""
		for _, l := range strings.Split(out, "\n") {
			if r, ok := strings.CutPrefix(l, "@@tmp "); ok {
				into = r
			}
		}
		if !strings.HasPrefix(into, tmpPrefix(tsp.dir)) {
			t.Fatalf("%s: no private folder: %q", rel, out)
		}
		srcCmd, dstCmd, _ := tarCmds(sp, tp, into)
		archive, errs, err := run(srcCmd, nil)
		if err != nil {
			t.Fatalf("%s: tar on the source: %v %s", rel, err, errs)
		}
		if _, errs, err := run(dstCmd, []byte(archive)); err != nil {
			t.Fatalf("%s: tar on the target: %v %s", rel, err, errs)
		}
		if _, errs, err := run(dstFinishCmd(dst, into, sp.what), nil); err != nil {
			t.Fatalf("%s: move into place: %v %s", rel, err, errs)
		}
		// Done again: the target has it now, nothing is touched.
		if out, _, _ := run(dstPrepareCmd(dst, tsp, "docker"), nil); !strings.Contains(out, "@@exists") {
			t.Fatalf("%s: second prepare: %q", rel, out)
		}
	}
	dstApp := filepath.Join(dstRoot, "home", "deployer", "agents", "api-gateway")
	if b, err := os.ReadFile(filepath.Join(dstApp, "consul", "data", "raft", "raft.db")); err != nil || string(b) != "raft" {
		t.Fatalf("nested file: %q %v", b, err)
	}
	if fi, err := os.Stat(filepath.Join(dstApp, "consul", "data", "raft", "raft.db")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("nested file mode: %v %v", fi.Mode(), err)
	}
	if fi, err := os.Stat(filepath.Join(dstApp, "traefik.yml")); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o640 {
		t.Fatalf("traefik.yml must be a file with mode 640: %v %v", fi, err)
	}
	// The folder above, created on the target like on the source.
	if fi, err := os.Stat(dstApp); err != nil || fi.Mode().Perm() != 0o750 {
		t.Fatalf("created folder mode: %v %v", fi.Mode(), err)
	}
	// No private folders left.
	if m, _ := filepath.Glob(filepath.Join(dstApp, ".serverdash-copy-*")); len(m) > 0 {
		t.Fatalf("left behind: %v", m)
	}
	if m, _ := filepath.Glob(filepath.Join(dstApp, "consul", ".serverdash-copy-*")); len(m) > 0 {
		t.Fatalf("left behind: %v", m)
	}

	// A missing source path says so; a failed copy's cleanup removes the private folder.
	if out, _, _ := run(srcProbeCmd(DataRef{DataPath, srcRoot + "/nope"}, "docker"), nil); !strings.Contains(out, "@@missing") {
		t.Fatalf("missing path: %q", out)
	}
	tmp := filepath.Join(dstRoot, ".serverdash-copy-abc123")
	_ = os.MkdirAll(filepath.Join(tmp, "half"), 0o755)
	if _, errs, err := run(dstCleanupCmd(DataRef{DataPath, dstRoot + "/x"}, tmp, "docker"), nil); err != nil {
		t.Fatal(err, errs)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatal("cleanup left the private folder")
	}
}
