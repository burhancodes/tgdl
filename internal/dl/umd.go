package dl

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/burhanverse/tgdl/internal/archive"
	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/diskgov"
)

var umdPrimaryHosts = []string{
	"fapello.com",
	"imaglr.com",
	"jpg5.su", "jpg6.su", "jpg7.cr",
	"saint.to", "saint2.su", "saint2.cr", "turbo.cr",
	"simpcity.cr",
}

var umdOverlapHosts = []string{
	"bunkr.ac", "bunkr.ci", "bunkr.cr", "bunkr.fi", "bunkr.ph", "bunkr.pk",
	"bunkr.ps", "bunkr.si", "bunkr.sk", "bunkr.ws", "bunkr.black", "bunkr.red",
	"bunkr.media", "bunkr.site", "bunkr.ru",
	"coomer.party", "coomer.st", "coomer.su", "coomer.cr",
	"cyberdrop.to", "cyberdrop.me", "cyberdrop.cr",
	"erome.com",
	"kemono.party", "kemono.su", "kemono.cr",
	"reddit.com",
	"redgifs.com",
}

func matchHostList(raw string, hosts []string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, h := range hosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

func IsUMDURL(raw string) bool {
	return matchHostList(raw, umdPrimaryHosts) || matchHostList(raw, umdOverlapHosts)
}

func IsUMDPrimaryHost(raw string) bool {
	return matchHostList(raw, umdPrimaryHosts)
}

var (
	umdExtTokenRE = regexp.MustCompile(`^[a-zA-Z0-9]+$`)
	umdAnsiRE     = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)
	umdProgressRE = regexp.MustCompile(`Downloading\s+\[(\d+)/(\d+)\]`)
	umdFoundRE    = regexp.MustCompile(`(\d+)\s+Found`)
)

func SanitizeUMDArgs(args []string) []string {
	var out []string
	validExt := func(v string) (string, bool) {
		var clean []string
		for _, part := range strings.Split(v, ",") {
			p := strings.ToLower(strings.TrimSpace(part))
			if p == "" || !umdExtTokenRE.MatchString(p) {
				return "", false
			}
			clean = append(clean, p)
		}
		if len(clean) == 0 {
			return "", false
		}
		return strings.Join(clean, ","), true
	}

	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		low := strings.ToLower(a)
		if low == "--no-cache" {
			out = append(out, "--no-cache")
			continue
		}
		flag := low
		val := ""
		hasEq := false
		if eq := strings.Index(low, "="); eq > 0 && strings.HasPrefix(low, "-") {
			flag = low[:eq]
			val = a[eq+1:]
			hasEq = true
		} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			val = strings.TrimSpace(args[i+1])
		} else {
			continue
		}

		switch flag {
		case "-l", "--limit":
			if n, err := strconv.Atoi(val); err == nil && n >= 1 {
				out = append(out, "-l", strconv.Itoa(n))
			}
			if !hasEq {
				i++
			}
		case "-p", "--parallel":
			if n, err := strconv.Atoi(val); err == nil && n >= 1 && n <= 10 {
				out = append(out, "-p", strconv.Itoa(n))
			}
			if !hasEq {
				i++
			}
		case "-e", "--extensions":
			if c, ok := validExt(val); ok {
				out = append(out, "-e", c)
			}
			if !hasEq {
				i++
			}
		}
	}
	return out
}

func hasNonEmptyCookies(path string) bool {
	if path == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, 2<<20))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			return true
		}
	}
	return false
}

func findUMD(cfg *config.Config) (string, bool) {
	if cfg != nil && strings.TrimSpace(cfg.UMDBinary) != "" {
		b := strings.TrimSpace(cfg.UMDBinary)
		if isFile(b) {
			return b, true
		}
		p, err := exec.LookPath(b)
		return p, err == nil
	}
	p, err := exec.LookPath("umd-dl")
	return p, err == nil
}

func buildUMDArgs(targetURL, dest, cookiesPath string, extra []string) []string {
	args := []string{"--no-telemetry"}
	if cookiesPath != "" {
		args = append(args, "--cookies-file", cookiesPath)
	}
	args = append(args, SanitizeUMDArgs(extra)...)
	args = append(args, "-d", dest, targetURL)
	return args
}

func (r *Runner) umdCmd(targetURL, dest, tmpHome string, o RunOpts) (*exec.Cmd, error) {
	bin, ok := findUMD(r.cfg)
	if !ok {
		return nil, fmt.Errorf("%w: umd-dl", ErrToolMissing)
	}
	cookiesPath := ""
	if ck := r.CookiesPath(o.UserID); hasNonEmptyCookies(ck) {
		cookiesPath = ck
	}
	args := buildUMDArgs(targetURL, dest, cookiesPath, o.ExtraArgs)
	wBin, wArgs := archive.WrapHeavy(bin, args...)
	cmd := exec.Command(wBin, wArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	env := make([]string, 0, len(os.Environ())+4)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "HOME=") || strings.HasPrefix(e, "XDG_CACHE_HOME=") || strings.HasPrefix(e, "XDG_CONFIG_HOME=") {
			continue
		}
		env = append(env, e)
	}
	env = append(env,
		"HOME="+tmpHome,
		"XDG_CACHE_HOME="+filepath.Join(tmpHome, ".cache"),
		"XDG_CONFIG_HOME="+filepath.Join(tmpHome, ".config"),
		"UMD_NO_TELEMETRY=1",
	)
	cmd.Env = env
	return cmd, nil
}

func openPTY() (*os.File, *os.File, error) {
	const (
		tiocgptn   = 0x80045430
		tiocsptlck = 0x40045431
	)
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), tiocsptlck, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		_ = master.Close()
		return nil, nil, errno
	}
	var ptn uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), tiocgptn, uintptr(unsafe.Pointer(&ptn))); errno != 0 {
		_ = master.Close()
		return nil, nil, errno
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", ptn), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

func runUMDProc(ctx context.Context, cmd *exec.Cmd, procs ProcRegistry, gate diskgov.Gate, onLine func(string)) (int, string, string, error) {
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return 0, "", "", err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return 0, "", "", err
	}

	master, slave, ptyErr := openPTY()
	if ptyErr == nil {
		cmd.Stdin = slave
		defer master.Close()
	}

	if err := cmd.Start(); err != nil {
		if slave != nil {
			_ = slave.Close()
		}
		return 0, "", "", err
	}
	if slave != nil {
		_ = slave.Close()
	}

	if procs != nil {
		procs.Register(cmd)
		defer procs.Unregister()
	}
	stopGate := watchSubprocGate(ctx, cmd, gate)
	defer stopGate()

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			killProcessGroup(cmd)
		case <-stop:
		}
	}()

	stdoutTail := archive.NewTailWriter(64 * 1024)
	stderrTail := archive.NewTailWriter(64 * 1024)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		var lineBuf []byte
		for {
			n, rerr := stdoutPipe.Read(buf)
			if n > 0 {
				_, _ = stdoutTail.Write(buf[:n])
				for _, b := range buf[:n] {
					if b == '\n' || b == '\r' {
						if len(lineBuf) > 0 {
							clean := strings.TrimSpace(umdAnsiRE.ReplaceAllString(string(lineBuf), ""))
							if clean != "" && onLine != nil {
								onLine(clean)
							}
							lineBuf = lineBuf[:0]
						}
					} else if len(lineBuf) < 4096 {
						lineBuf = append(lineBuf, b)
					}
				}
			}
			if rerr != nil {
				if len(lineBuf) > 0 && onLine != nil {
					clean := strings.TrimSpace(umdAnsiRE.ReplaceAllString(string(lineBuf), ""))
					if clean != "" {
						onLine(clean)
					}
				}
				break
			}
		}
		_, _ = io.Copy(io.Discard, stdoutPipe)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(stderrTail, stderrPipe)
	}()

	wg.Wait()
	werr := cmd.Wait()
	if ctx.Err() != nil {
		return 0, stdoutTail.String(), stderrTail.String(), ctx.Err()
	}
	if ee := (*exec.ExitError)(nil); errors.As(werr, &ee) {
		return ee.ExitCode(), stdoutTail.String(), stderrTail.String(), nil
	}
	if werr != nil {
		return 0, stdoutTail.String(), stderrTail.String(), werr
	}
	return 0, stdoutTail.String(), stderrTail.String(), nil
}

func (r *Runner) runUMD(ctx context.Context, targetURL, dest string, o RunOpts, base int, before map[string]struct{}) (bool, string, map[string]struct{}, error) {
	baseTmp := ""
	if r.cfg != nil && r.cfg.DownloadsDir() != "" {
		if _, err := os.Stat(r.cfg.DownloadsDir()); err == nil {
			baseTmp = r.cfg.DownloadsDir()
		}
	}
	tmpHome, err := os.MkdirTemp(baseTmp, "job_umd_tmp_")
	if err != nil {
		return false, "", nil, err
	}
	defer os.RemoveAll(tmpHome)
	if o.RegisterTempDir != nil {
		release := o.RegisterTempDir(tmpHome)
		defer release()
	}

	cmd, err := r.umdCmd(targetURL, dest, tmpHome, o)
	if err != nil {
		return false, "", nil, err
	}

	slog.Info("umd-dl run", "url", targetURL, "user_id", o.UserID)

	var mu sync.Mutex
	var fatalErrs []string
	code, outTail, errTail, err := runUMDProc(ctx, cmd, o.Procs, o.Gate, func(line string) {
		if strings.Contains(line, "🧨") {
			mu.Lock()
			fatalErrs = append(fatalErrs, strings.TrimSpace(strings.TrimPrefix(line, "🧨")))
			mu.Unlock()
		}
		if m := umdProgressRE.FindStringSubmatch(line); m != nil && o.OnProgress != nil {
			doneCount, _ := strconv.Atoi(m[1])
			o.OnProgress(base+doneCount, "", targetURL)
			return
		}
		if m := umdFoundRE.FindStringSubmatch(line); m != nil && o.OnProgress != nil {
			foundCount, _ := strconv.Atoi(m[1])
			o.OnProgress(base+foundCount, "", targetURL)
		}
	})
	if err != nil {
		return false, "", nil, err
	}

	after := fileSet(dest)
	mu.Lock()
	errMsg := strings.Join(fatalErrs, "\n")
	mu.Unlock()
	if errMsg == "" {
		errMsg = strings.TrimSpace(errTail)
	}
	if errMsg == "" {
		cleanOut := umdAnsiRE.ReplaceAllString(outTail, "")
		errMsg = lastChars(strings.TrimSpace(cleanOut), 3000)
	} else {
		errMsg = lastChars(errMsg, 3000)
	}

	ok := code == 0 && len(fatalErrs) == 0 && (countNew(before, after) > 0 || len(after) > 0)
	if !ok {
		slog.Info("umd-dl failed or produced no files", "url", targetURL, "code", code, "fatal", len(fatalErrs) > 0)
	}
	return ok, errMsg, after, nil
}

var _ = bytes.MinRead
