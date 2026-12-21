package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
)

func cmdMount(args []string) {
	if hasFlag(args, "--status") {
		printMountStatus()
		return
	}
	opts, err := parseMountArgs(args)
	if err != nil {
		fatal("%v", err)
	}
	if opts.daemon && !hasFlag(args, "--internal-serve") {
		child := append([]string{"mount"}, args...)
		child = append(child, "--internal-serve")
		if err := daemonize(child); err != nil {
			fatal("could not start the mount in the background: %v", err)
		}
		return
	}
	if err := runMount(opts); err != nil {
		fatal("%v", err)
	}
}

func cmdUnmount(args []string) {
	pos := positional(args)
	if len(pos) < 1 {
		usageError("unmount <mountpoint>")
	}
	if err := unmountPath(pos[0], unmountOpts{force: hasFlag(args, "--force"), drainTimeout: mountDrainTimeout(args)}); err != nil {
		fatal("%v", err)
	}
}

type unmountOpts struct {
	force        bool
	drainTimeout time.Duration
}

type mountOpts struct {
	prefix       string
	mountpoint   string
	protocol     string
	cacheSize    int64
	pollInterval time.Duration
	readOnly     bool
	daemon       bool
	allowOther   bool
	webdavAddr   string
	persistCache bool
	drainTimeout time.Duration
}

func parseMountArgs(args []string) (mountOpts, error) {
	var o mountOpts
	o.protocol = "auto"
	o.cacheSize = vfs.DefaultCacheSize
	o.pollInterval = vfs.DefaultPollInterval
	o.readOnly = hasFlag(args, "--read-only")
	o.daemon = hasFlag(args, "--daemon")
	o.allowOther = hasFlag(args, "--allow-other")
	o.persistCache = hasFlag(args, "--persist-cache")
	if v, ok := flagValue(args, "--protocol"); ok {
		o.protocol = strings.ToLower(strings.TrimSpace(v))
	}
	switch o.protocol {
	case "auto", "nfs", "fuse", "webdav":
	default:
		return o, fmt.Errorf("--protocol must be auto, nfs, fuse, or webdav")
	}
	if v, ok := flagValue(args, "--cache-size"); ok {
		n, err := parseByteSize(v)
		if err != nil || n <= 0 {
			return o, fmt.Errorf("--cache-size must be a size such as 512MB")
		}
		o.cacheSize = n
	}
	if v, ok := flagValue(args, "--poll-interval"); ok {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return o, fmt.Errorf("--poll-interval must be a duration such as 5s")
		}
		o.pollInterval = d
	}
	if v, ok := flagValue(args, "--drain-timeout"); ok {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return o, fmt.Errorf("--drain-timeout must be a duration such as 5m")
		}
		o.drainTimeout = d
	} else {
		o.drainTimeout = mountDrainTimeout(args)
	}
	if v, ok := flagValue(args, "--webdav-addr"); ok {
		o.webdavAddr = v
	}
	pos := positional(args)
	switch len(pos) {
	case 1:
		o.mountpoint = pos[0]
	case 2:
		o.prefix = strings.Trim(filepath.ToSlash(pos[0]), "/")
		o.mountpoint = pos[1]
	default:
		return o, fmt.Errorf("usage: tessera mount [remote-prefix] <mountpoint>")
	}
	if o.prefix != "" {
		if isReservedSyncPath(o.prefix) || isInternalPath(o.prefix) {
			return o, fmt.Errorf("%q is reserved for Tessera internals", o.prefix)
		}
	}
	return o, nil
}

func chooseProtocol(want string) (string, error) {
	if want != "auto" {
		if want == "fuse" && runtime.GOOS != "linux" {
			return "", fmt.Errorf("FUSE mounts are available on Linux. Use --protocol nfs on macOS or --protocol webdav on Windows")
		}
		return want, nil
	}
	switch runtime.GOOS {
	case "linux":
		if fuseAvailable() {
			return "fuse", nil
		}
		return "nfs", nil
	case "darwin":
		return "nfs", nil
	case "windows":
		return "webdav", nil
	default:
		return "nfs", nil
	}
}

func runMount(opts mountOpts) error {
	protocol, err := chooseProtocol(opts.protocol)
	if err != nil {
		return err
	}
	if opts.mountpoint != "-" {
		if err := os.MkdirAll(opts.mountpoint, 0755); err != nil && runtime.GOOS != "windows" {
			return fmt.Errorf("could not create mountpoint %s: %v", opts.mountpoint, err)
		}
	}

	store, cleanup, err := openMountStore()
	if err != nil {
		return err
	}
	defer cleanup()

	home, err := configDir()
	if err != nil {
		return err
	}
	id := mountID(opts.mountpoint)
	cacheDir := filepath.Join(home, "mounts", id, "cache")
	stagingDir := filepath.Join(home, "mounts", id, "staging")

	cfg, _ := loadConfig()
	fs, err := vfs.New(store, vfs.Options{
		Prefix:          opts.prefix,
		CacheDir:        cacheDir,
		StagingDir:      stagingDir,
		CacheSize:       opts.cacheSize,
		PollInterval:    opts.pollInterval,
		ReadOnly:        opts.readOnly,
		PersistCache:    opts.persistCache,
		ShutdownTimeout: opts.drainTimeout,
		Device:          machineName(),
		Log: func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, format+"\n", args...)
		},
		IsPaymentRequired: func(err error) bool {
			if _, ok := asPaymentRequired(err); ok {
				return true
			}
			return isFundsError(err) || isAccountBlockedError(err)
		},
		CanUpload: func() error {
			if cfg == nil {
				return nil
			}
			return refuseUploadIfBlocked(cfg)
		},
	})
	if err != nil {
		return fmt.Errorf("could not open the Tessera filesystem: %v", err)
	}
	defer fs.Close()

	var (
		addr     string
		nfsSrv   *nfsMount
		davSrv   *webdavMount
		fuseSrv  *fuseMount
		needOS   = opts.mountpoint != "-"
		headless = opts.webdavAddr != "" && protocol == "webdav"
	)

	switch protocol {
	case "nfs":
		nfsSrv, err = startNFS(fs)
		if err != nil {
			return err
		}
		defer nfsSrv.Close()
		addr = nfsSrv.addr
	case "webdav":
		davSrv, err = startWebDAV(fs, opts.webdavAddr)
		if err != nil {
			return err
		}
		defer davSrv.Close()
		addr = davSrv.addr
	case "fuse":
		if !fuseAvailable() {
			fmt.Fprintln(os.Stderr, "FUSE is not available on this machine; falling back to a local NFS mount.")
			protocol = "nfs"
			nfsSrv, err = startNFS(fs)
			if err != nil {
				return err
			}
			defer nfsSrv.Close()
			addr = nfsSrv.addr
		}
	}

	if protocol == "fuse" {
		fuseSrv, err = startFUSE(fs, opts.mountpoint, opts.allowOther, opts.readOnly)
		if err != nil {
			return err
		}
		defer fuseSrv.Close()
	} else if needOS && !headless {
		if err := osMount(protocol, addr, opts.mountpoint, opts.allowOther); err != nil {
			return err
		}
	}

	rec := MountRecord{
		ID:         id,
		Mountpoint: absOr(opts.mountpoint),
		Prefix:     opts.prefix,
		Protocol:   protocol,
		Addr:       addr,
		PID:        os.Getpid(),
		ReadOnly:   opts.readOnly,
		CacheDir:   cacheDir,
		StagingDir: stagingDir,
		StartedAt:  time.Now(),
	}
	_ = saveMountRecord(rec)
	defer removeMountRecord(id)

	printMountReady(opts, protocol, addr, fs)
	if st := fs.Status(); st.WritesPaused {
		fmt.Fprintln(os.Stderr, st.PauseReason)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	if protocol == "fuse" && fuseSrv != nil {
		done := make(chan struct{})
		go func() {
			fuseSrv.Wait()
			close(done)
		}()
		select {
		case <-sig:
		case <-done:
		}
	} else {
		<-sig
	}

	if fs.PendingCount() > 0 || fs.StagedCount() > 0 {
		fmt.Println("Finishing uploads…")
	}
	closeErr := fs.Close()
	if closeErr != nil {
		left := countStagingPayloads(stagingDir)
		fmt.Fprintf(os.Stderr, "Some files could not be uploaded before unmount: %v\n", closeErr)
		if left > 0 {
			fmt.Fprintf(os.Stderr, "%d file(s) remain unsynced in staging.\n", left)
		}
	}

	fmt.Println("Unmounting…")
	var unmountErr error
	if protocol == "fuse" && fuseSrv != nil {
		unmountErr = fuseSrv.Close()
	} else if needOS && !headless {
		unmountErr = osUnmount(protocol, opts.mountpoint)
	}
	if unmountErr != nil {
		if closeErr != nil {
			return fmt.Errorf("%v; also could not detach the mount: %w", closeErr, unmountErr)
		}
		return unmountErr
	}
	return closeErr
}

func printMountReady(opts mountOpts, protocol, addr string, fs *vfs.FS) {
	remote := opts.prefix
	if remote == "" {
		remote = "all files"
	}
	fmt.Printf("Mounted %s at %s using %s.\n", remote, opts.mountpoint, protocol)
	if addr != "" {
		fmt.Printf("Local server: %s\n", addr)
	}
	if protocol == "webdav" {
		fmt.Printf("WebDAV address: http://%s/\n", addr)
	}
	fmt.Println("Press Ctrl-C to unmount, or run: tessera unmount " + opts.mountpoint)
	if opts.readOnly {
		fmt.Println("This mount is read-only.")
	}
}

func unmountPath(mountpoint string, opts unmountOpts) error {
	rec, ok, err := findMountRecord(mountpoint)
	if err != nil {
		return err
	}
	if !ok {
		// A leftover kernel mount with no Tessera record can still be cleared.
		// A path that was never mounted must keep the existing clear error.
		present, presentErr := anyMountPresent(mountpoint)
		if presentErr == nil && !present {
			return fmt.Errorf("no active Tessera mount at %s", mountpoint)
		}
		if err := unmountOS("auto", mountpoint); err != nil {
			return fmt.Errorf("no active Tessera mount at %s", mountpoint)
		}
		fmt.Printf("Unmounted %s.\n", mountpoint)
		return nil
	}

	stagingDir := rec.StagingDir
	if stagingDir == "" && rec.CacheDir != "" {
		stagingDir = filepath.Join(filepath.Dir(rec.CacheDir), "staging")
	}
	timeout := opts.drainTimeout
	if timeout <= 0 {
		timeout = mountDrainTimeout(nil)
	}

	timedOut := false
	forced := opts.force
	if rec.PID > 0 && rec.PID != os.Getpid() && processAlive(rec.PID) {
		proc, err := os.FindProcess(rec.PID)
		if err == nil {
			_ = proc.Signal(syscall.SIGTERM)
			if forced {
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) && processAlive(rec.PID) {
					time.Sleep(100 * time.Millisecond)
				}
			} else {
				started := time.Now()
				lastProgress := time.Now()
				lastLeft := countStagingPayloads(stagingDir)
				notified := false
				for processAlive(rec.PID) {
					if !notified && time.Since(started) >= 2*time.Second {
						fmt.Println("Waiting for pending uploads to finish...")
						notified = true
					}
					left := countStagingPayloads(stagingDir)
					if left < lastLeft {
						lastLeft = left
						lastProgress = time.Now()
					}
					if time.Since(lastProgress) >= timeout {
						timedOut = true
						break
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
			if processAlive(rec.PID) {
				_ = proc.Kill()
				killDeadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(killDeadline) && processAlive(rec.PID) {
					time.Sleep(50 * time.Millisecond)
				}
			}
		}
	}

	protocol := rec.Protocol
	if protocol != "fuse" && protocol != "nfs" && protocol != "webdav" {
		protocol = "auto"
	}
	// The daemon often detaches the kernel mount itself before exiting.
	// Skip a second unmount when the mount table no longer lists it.
	detachErr := detachTrackedMount(protocol, rec.Mountpoint, mountpoint)

	left := countStagingPayloads(stagingDir)
	if rec.CacheDir != "" {
		_ = os.RemoveAll(rec.CacheDir)
	}
	removeMountRecord(rec.ID)

	if left > 0 {
		msg := fmt.Sprintf("%d file(s) remain unsynced in staging", left)
		if forced {
			msg = "forced unmount: " + msg
		} else if timedOut {
			msg = "unmount drain timed out: " + msg
		}
		if detachErr != nil {
			return fmt.Errorf("%s; the kernel mount may still need a manual detach: %v", msg, detachErr)
		}
		fmt.Fprintf(os.Stderr, "Unmounted %s, but %s.\n", mountpoint, msg)
		return fmt.Errorf("%s", msg)
	}
	if timedOut {
		msg := "unmount drain timed out before the mount process finished"
		if detachErr != nil {
			return fmt.Errorf("%s; the kernel mount may still need a manual detach: %v", msg, detachErr)
		}
		return fmt.Errorf("%s", msg)
	}
	if detachErr != nil {
		return detachErr
	}
	fmt.Printf("Unmounted %s.\n", mountpoint)
	return nil
}

func mountDrainTimeout(args []string) time.Duration {
	if v, ok := flagValue(args, "--drain-timeout"); ok {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	if v := strings.TrimSpace(os.Getenv("TESSERA_MOUNT_DRAIN_TIMEOUT")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return vfs.DefaultShutdownTimeout
}

func countStagingPayloads(dir string) int {
	if dir == "" {
		return 0
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		n++
	}
	return n
}

func openMountStore() (vfs.Store, func(), error) {
	if os.Getenv("TESSERA_MOUNT_MEMSTORE") != "" {
		store := vfs.NewMemStore()
		if sample := os.Getenv("TESSERA_MOUNT_MEMSTORE_FILE"); sample != "" {
			store.Put(sample, os.Getenv("TESSERA_MOUNT_MEMSTORE_DATA"))
		}
		return store, func() {}, nil
	}
	cfg, err := loadConfig()
	if err != nil {
		return nil, nil, fmt.Errorf("Not logged in. Run 'tessera login' first.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	sdk, cleanup, err := connectSDK(ctx, cfg)
	cancel()
	if err != nil {
		return nil, nil, err
	}
	return &remoteVFSStore{rt: NewRemote(sdk), root: cfg.AppID}, cleanup, nil
}

func absOr(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}

func waitForDaemonMount(args []string, pid int) error {
	mountArgs := args
	if len(mountArgs) > 0 && mountArgs[0] == "mount" {
		mountArgs = mountArgs[1:]
	}
	opts, err := parseMountArgs(mountArgs)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if pid > 0 && !processAlive(pid) {
			return fmt.Errorf("the background mount exited before it was ready")
		}
		if rec, ok, err := findMountRecord(opts.mountpoint); err == nil && ok && rec.PID == pid {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("the background mount did not become ready in time")
}
