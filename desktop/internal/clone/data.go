package clone

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"serverdash/internal/ops"
	"serverdash/internal/sshpool"
)

// Data kinds (DataRef.Kind): what is copied from the source before the containers are created.
const (
	DataPath   = "path"   // a file or folder of the source host, bind-mounted into a container
	DataVolume = "volume" // the content of a named volume
)

// DataRef is a bind-mounted file or folder, or a named volume, whose content the clone copies from the source
// to the target (tar through this computer, compressed, owners and permissions kept). Only what the target does
// not have yet is copied: an existing path or volume on the target is never overwritten.
type DataRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"` // the absolute path, or the volume's name
}

var volumeNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

// suS runs the rest of a command as root when the login is not root and sudo works without a password.
const suS = `S=""; if [ "$(id -u)" -ne 0 ] && sudo -n true 2>/dev/null; then S="sudo -n"; fi; `

func (d DataRef) label() string {
	if d.Kind == DataVolume {
		return "volume " + d.Name
	}
	return d.Name
}

// validData checks the data refs of a plan: each one must be a bind source or a named volume of its containers.
func (p Plan) validData() error {
	binds, vols := map[string]bool{}, map[string]bool{}
	for _, s := range p.Specs {
		for _, b := range s.Binds {
			binds[b.Source] = true
		}
		for _, v := range s.Volumes {
			vols[v] = true
		}
	}
	for _, d := range p.Data {
		switch d.Kind {
		case DataPath:
			c := path.Clean(d.Name)
			if !strings.HasPrefix(d.Name, "/") || c != d.Name || c == "/" || strings.ContainsAny(d.Name, "\x00\n\r") || systemDirRe.MatchString(d.Name) {
				return fmt.Errorf("cannot copy %q: not a path the clone copies", d.Name)
			}
			if !binds[d.Name] {
				return fmt.Errorf("%s is not mounted into the containers", d.Name)
			}
		case DataVolume:
			if !volumeNameRe.MatchString(d.Name) {
				return fmt.Errorf("invalid volume name %q", d.Name)
			}
			if !vols[d.Name] {
				return fmt.Errorf("volume %s is not used by the containers", d.Name)
			}
		default:
			return fmt.Errorf("unknown data kind %q", d.Kind)
		}
	}
	return nil
}

// PlanData lists what is copied, each once, in order: a path inside another copied folder is left out (the
// folder brings it).
func PlanData(p Plan) []DataRef {
	var out []DataRef
	var dirs []string
	for _, d := range p.Data {
		if slices.Contains(out, d) {
			continue
		}
		if d.Kind == DataPath {
			dirs = append(dirs, d.Name)
		}
		out = append(out, d)
	}
	return slices.DeleteFunc(out, func(d DataRef) bool {
		return d.Kind == DataPath && slices.ContainsFunc(dirs, func(o string) bool { return strings.HasPrefix(d.Name, o+"/") })
	})
}

// DataSizes measures each ref on the source server (du), in bytes; -1 when it cannot be read.
func DataSizes(ctx context.Context, src Side, refs []DataRef) ([]int64, error) {
	var sb strings.Builder
	sb.WriteString(suS)
	dk := sshpool.DockerBin(src.Srv)
	for i, d := range refs {
		switch d.Kind {
		case DataPath:
			fmt.Fprintf(&sb, `echo "@@size %d $($S du -sk -- %s 2>/dev/null | cut -f1)"; `, i, ops.Quote(d.Name))
		case DataVolume:
			fmt.Fprintf(&sb, `mp=$(%s volume inspect --format '{{.Mountpoint}}' -- %s 2>/dev/null) && echo "@@size %d $($S du -sk -- "$mp" 2>/dev/null | cut -f1)"; `, dk, ops.Quote(d.Name), i)
		}
	}
	sb.WriteString("true")
	out, err := run(ctx, src.Conn, sb.String(), "du", 3*time.Minute)
	if err != nil {
		return nil, err
	}
	sizes := make([]int64, len(refs))
	for i := range sizes {
		sizes[i] = -1
	}
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "@@size ")
		f := strings.Fields(rest)
		if !ok || len(f) != 2 {
			continue
		}
		i, err1 := strconv.Atoi(f[0])
		kb, err2 := strconv.ParseInt(f[1], 10, 64)
		if err1 == nil && err2 == nil && i >= 0 && i < len(sizes) {
			sizes[i] = kb << 10
		}
	}
	return sizes, nil
}

// CopyData copies each ref from the source to the target, before the containers are created. Progress goes to j;
// it stops when ctx is cancelled. A failed copy leaves nothing behind on the target, so running it again starts over.
func CopyData(ctx context.Context, j *Job, refs []DataRef, src, dst Side) {
	for i, d := range refs {
		if ctx.Err() != nil {
			return
		}
		j.Data(i, "working", "")
		exists, err := copyData(ctx, j, i, d, src, dst)
		switch {
		case ctx.Err() != nil:
			j.Data(i, "cancelled", "")
		case err != nil:
			j.DataLog(i, err.Error())
			j.Data(i, "failed", err.Error())
		case exists:
			j.Data(i, "exists", "")
		default:
			j.Data(i, "ok", "")
		}
	}
}

// probe is what the source says about a ref before the copy.
type probe struct {
	dir   string    // the folder tar runs in (-C)
	what  string    // the name tar archives in it ("." for a volume)
	size  int64     // bytes, -1 when unknown
	gzip  bool      // gzip is there
	gnu   bool      // GNU tar (keeps numeric owners)
	above []dirStat // the folders above a path, nearest first
}

type dirStat struct {
	path, mode string
	uid, gid   int
}

func parseProbe(out string) (p probe, missing bool) {
	p.size = -1
	for _, line := range strings.Split(out, "\n") {
		tag, rest, _ := strings.Cut(strings.TrimRight(line, "\r"), " ")
		switch tag {
		case "@@missing":
			missing = true
		case "@@gzip":
			p.gzip = true
		case "@@gnu":
			p.gnu = true
		case "@@mp":
			p.dir = rest
		case "@@size":
			if kb, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64); err == nil {
				p.size = kb << 10
			}
		case "@@dir":
			f := strings.SplitN(rest, " ", 4)
			if len(f) == 4 && modeRe.MatchString(f[0]) {
				uid, e1 := strconv.Atoi(f[1])
				gid, e2 := strconv.Atoi(f[2])
				if e1 == nil && e2 == nil {
					p.above = append(p.above, dirStat{path: f[3], mode: f[0], uid: uid, gid: gid})
				}
			}
		}
	}
	return p, missing
}

const toolsProbe = `command -v gzip >/dev/null 2>&1 && echo @@gzip; tar --version 2>/dev/null | grep -q GNU && echo @@gnu; true`

// srcProbeCmd asks the source about a ref: is it there, its size, the folders above a path (mode, owner), the
// mountpoint of a volume, and the tools.
func srcProbeCmd(d DataRef, dk string) string {
	if d.Kind == DataVolume {
		return suS + fmt.Sprintf(`mp=$(%s volume inspect --format '{{.Mountpoint}}' -- %s 2>/dev/null) || { echo @@missing; exit 0; }; `, dk, ops.Quote(d.Name)) +
			`echo "@@mp $mp"; echo "@@size $($S du -sk -- "$mp" 2>/dev/null | cut -f1)"; ` + toolsProbe
	}
	return suS + `p=` + ops.Quote(d.Name) + `; $S test -e "$p" || { echo @@missing; exit 0; }; ` +
		`echo "@@size $($S du -sk -- "$p" 2>/dev/null | cut -f1)"; ` +
		`d=$(dirname -- "$p"); while [ "$d" != / ]; do echo "@@dir $($S stat -c '%a %u %g' -- "$d" 2>/dev/null) $d"; d=$(dirname -- "$d"); done; ` + toolsProbe
}

// dstPrepareCmd readies the target: still missing? A path gets the folders above it, created like on the source
// (owner, mode), and a private folder next to it to unpack into ("@@tmp"), renamed when complete. A volume is
// created ("@@mp" is where its data goes).
func dstPrepareCmd(d DataRef, sp probe, dk string) string {
	q := ops.Quote
	if d.Kind == DataVolume {
		return suS + fmt.Sprintf(`if %[1]s volume inspect -- %[2]s >/dev/null 2>&1; then echo @@exists; exit 0; fi; `+
			`%[1]s volume create -- %[2]s >/dev/null || exit 1; echo "@@mp $(%[1]s volume inspect --format '{{.Mountpoint}}' -- %[2]s)"; `, dk, q(d.Name)) + toolsProbe
	}
	var sb strings.Builder
	sb.WriteString(suS + `p=` + q(d.Name) + `; if $S test -e "$p" || [ -L "$p" ]; then echo @@exists; exit 0; fi; `)
	for k := len(sp.above) - 1; k >= 0; k-- { // from the top down
		a := sp.above[k]
		fmt.Fprintf(&sb, `d=%s; if ! $S test -d "$d"; then $S mkdir -p -- "$d" || exit 1; $S chown %d:%d -- "$d" 2>/dev/null; $S chmod %s -- "$d"; echo "created folder $d"; fi; `,
			q(a.path), a.uid, a.gid, a.mode)
	}
	// Folders the source could not describe (no permission there): created plainly.
	fmt.Fprintf(&sb, `$S mkdir -p -- %s || exit 1; `, q(sp.dir))
	fmt.Fprintf(&sb, `t=$($S mktemp -d -- %s) || exit 1; echo "@@tmp $t"; `, q(path.Join(sp.dir, ".serverdash-copy-XXXXXX")))
	sb.WriteString(toolsProbe)
	return sb.String()
}

// tmpPrefix is how the private folder of a path's copy starts (dir is the folder the path is in).
func tmpPrefix(dir string) string { return strings.TrimSuffix(dir, "/") + "/.serverdash-copy-" }

// dstCleanupCmd undoes dstPrepareCmd after a failure: the private folder, or the volume that was created.
func dstCleanupCmd(d DataRef, into, dk string) string {
	if d.Kind == DataVolume {
		return suS + dk + " volume rm -- " + ops.Quote(d.Name)
	}
	return suS + `$S rm -rf -- ` + ops.Quote(into)
}

// tarCmds are the two ends of the copy: tar on the source, compressed when both have gzip, and tar on the target
// into the folder "into". GNU tar keeps numeric owners (the users inside containers rarely exist on the host). It
// exits 1 when a file changed while it was read (a running database): the copy is still made, "@@changed" says so.
func tarCmds(sp, tp probe, into string) (src, dst, shown string) {
	c, x := "-c", "-x"
	if sp.gzip && tp.gzip {
		c, x = c+"z", x+"z"
	}
	c, x = c+"f", x+"f"
	sopt, topt := "", ""
	if sp.gnu {
		sopt = " --numeric-owner"
	}
	if tp.gnu {
		topt = " --numeric-owner -p"
	}
	src = suS + fmt.Sprintf(`$S tar %s -%s -C %s -- %s; rc=$?; if [ $rc -eq 1 ]; then echo "@@changed" >&2; exit 0; fi; exit $rc`,
		c, sopt, ops.Quote(sp.dir), ops.Quote(sp.what))
	dst = suS + fmt.Sprintf(`$S tar %s -%s -C %s`, x, topt, ops.Quote(into))
	shown = fmt.Sprintf("$ tar %s - -C %s %s | tar %s - -C %s", c, sp.dir, sp.what, x, into)
	return src, dst, shown
}

// dstFinishCmd moves a copied path from the private folder to its place.
func dstFinishCmd(d DataRef, into, what string) string {
	q := ops.Quote
	return suS + fmt.Sprintf(`$S mv -- %s %s && $S rmdir -- %s`, q(path.Join(into, what)), q(d.Name), q(into))
}

func execErr(res sshpool.Result, err error) error {
	if err == nil && res.Code != 0 {
		err = errors.New(cmp.Or(strings.TrimSpace(res.Stderr+"\n"+res.Stdout), fmt.Sprintf("exit %d", res.Code)))
	}
	return err
}

// copyData copies one ref; exists is true when the target already has it (left as it is).
func copyData(ctx context.Context, j *Job, i int, d DataRef, src, dst Side) (exists bool, err error) {
	// 1. The source.
	res, err := src.Conn.Exec(ctx, srcProbeCmd(d, sshpool.DockerBin(src.Srv)), 3*time.Minute)
	if err != nil {
		return false, fmt.Errorf("cannot read %s on %s: %w", d.label(), src.Srv.Name, err)
	}
	sp, missing := parseProbe(res.Stdout)
	if missing {
		return false, fmt.Errorf("%s is not on %s any more", d.label(), src.Srv.Name)
	}
	if d.Kind == DataPath {
		sp.dir, sp.what = path.Dir(d.Name), path.Base(d.Name)
	} else if sp.what = "."; !strings.HasPrefix(sp.dir, "/") {
		return false, fmt.Errorf("cannot find where volume %s keeps its data on %s", d.Name, src.Srv.Name)
	}
	j.DataSize(i, sp.size)

	// 2. The target.
	ddk := sshpool.DockerBin(dst.Srv)
	res, err = dst.Conn.Exec(ctx, dstPrepareCmd(d, sp, ddk), time.Minute)
	if err = execErr(res, err); err != nil {
		return false, fmt.Errorf("cannot prepare %s on %s: %w", d.label(), dst.Srv.Name, err)
	}
	if strings.Contains(res.Stdout, "@@exists") {
		j.DataLog(i, "Already on "+dst.Srv.Name+": left as it is.")
		return true, nil
	}
	tp, _ := parseProbe(res.Stdout)
	into := tp.dir // a volume's mountpoint
	for _, line := range strings.Split(res.Stdout, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "created folder ") {
			j.DataLog(i, t)
		} else if rest, ok := strings.CutPrefix(t, "@@tmp "); ok && d.Kind == DataPath {
			into = rest
		}
	}
	undo := func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _ = dst.Conn.Exec(c, dstCleanupCmd(d, into, ddk), 30*time.Second)
	}
	switch {
	case d.Kind == DataPath && !strings.HasPrefix(into, tmpPrefix(sp.dir)):
		return false, fmt.Errorf("cannot create a temporary folder in %s on %s", sp.dir, dst.Srv.Name)
	case !strings.HasPrefix(into, "/"):
		undo()
		return false, fmt.Errorf("cannot find where volume %s keeps its data on %s", d.Name, dst.Srv.Name)
	}

	// 3. tar on the source | tar on the target, through this computer.
	srcCmd, dstCmd, shown := tarCmds(sp, tp, into)
	j.DataLog(i, shown+"   (from "+src.Srv.Name+" to "+dst.Srv.Name+", through this computer)")
	from, err := src.Conn.Start(srcCmd)
	if err != nil {
		undo()
		return false, fmt.Errorf("cannot start tar on %s: %w", src.Srv.Name, err)
	}
	defer from.Close()
	to, err := dst.Conn.Start(dstCmd)
	if err != nil {
		undo()
		return false, fmt.Errorf("cannot start tar on %s: %w", dst.Srv.Name, err)
	}
	defer to.Close()
	stop := context.AfterFunc(ctx, func() { from.Close(); to.Close() })
	defer stop()

	var sent atomic.Int64
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(400 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				j.DataBytes(i, sent.Load())
			}
		}
	}()
	_, cerr := io.Copy(countWriter{to.Stdin, &sent}, from.Stdout)
	_ = to.Stdin.Close()
	close(done)
	j.DataBytes(i, sent.Load())
	if cerr != nil {
		from.Close() // the target stopped reading: the source would wait on a full pipe forever
	}
	serr := from.Wait()
	_, _ = io.Copy(io.Discard, to.Stdout)
	terr := to.Wait()
	if serr == nil {
		for _, line := range strings.Split(from.Stderr(), "\n") {
			if line = strings.TrimSpace(line); line != "" && line != "@@changed" {
				j.DataLog(i, line)
			}
		}
	}
	if strings.Contains(from.Stderr(), "@@changed") {
		j.DataLog(i, "Some files changed while they were read (the container runs on the source): they are copied as they were at that moment.")
	}
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case terr != nil:
		err = fmt.Errorf("writing %s on %s: %w", d.label(), dst.Srv.Name, terr)
	case serr != nil:
		err = fmt.Errorf("reading %s on %s: %w", d.label(), src.Srv.Name, serr)
	case cerr != nil:
		err = fmt.Errorf("the copy was interrupted: %w", cerr)
	}
	if err != nil {
		undo()
		return false, err
	}

	// 4. A path: move it from the private folder to its place.
	if d.Kind == DataPath {
		res, err := dst.Conn.Exec(ctx, dstFinishCmd(d, into, sp.what), time.Minute)
		if err = execErr(res, err); err != nil {
			undo()
			return false, fmt.Errorf("moving %s into place on %s: %w", d.Name, dst.Srv.Name, err)
		}
	}
	j.DataLog(i, fmt.Sprintf("Copied (%s sent).", humanBytes(sent.Load())))
	return false, nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
