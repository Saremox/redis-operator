// Package run implements the run command of the instance manager. The
// manager runs as PID 1, so it reaps zombie processes. It removes old RDB
// tempfiles before Redis starts, and it sends SIGKILL when Redis does not stop
// after SIGTERM. It does not restart Redis: when Redis exits, the manager
// exits too.
package run

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/saremox/redis-operator/cmd/instance/acl"
	"github.com/saremox/redis-operator/cmd/instance/rdbclean"
)

// healthServer is the global health server instance.
var healthServer *HealthServer

const (
	defaultDataDir      = "/data"
	defaultDBFilename   = "dump.rdb"
	defaultRedisConf    = "/redis/redis.conf"
	defaultRedisCommand = "redis-server"
	// rdbTempfilePrefix is the prefix that Redis gives the tempfile of a save.
	rdbTempfilePrefix = "temp-"
)

// The shutdown sends SIGKILL after gracefulShutdownTimeout, and gives up
// after maxShutdownTimeout. A gracefulShutdownTimeout of 0 sends no SIGKILL:
// the kubelet ends the pod at terminationGracePeriodSeconds, and a save that
// the manager cuts short loses the writes since the last save. They are
// variables so that tests can make them short.
var (
	gracefulShutdownTimeout time.Duration
	maxShutdownTimeout      = 30 * time.Second
)

// redisCommand is a variable so that tests can run a stand-in process.
var redisCommand = defaultRedisCommand

// readDir is a variable so that tests can inject directory read faults.
var readDir = os.ReadDir

var (
	dataDir     string
	dbFilename  string
	redisConf   string
	healthPort  int
	redisPort   string
	maxLinkDown time.Duration
	authFile    string
	aclFile     string
)

func NewCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run Redis with instance management",
		Long: `Run redis-server as a child process of this manager, which runs as PID 1.

At start, the command:
  1. Removes the temp-*.rdb files, so that the tempfile of a save that
     crashed does not fill the disk.
  2. Starts the health server.
  3. Starts redis-server as a child process.

The manager reaps zombie processes, because it is PID 1. On SIGTERM, SIGINT
or SIGQUIT, it sends SIGTERM to Redis. With --shutdown-timeout it also sends
SIGKILL after that time. Without it, the kubelet ends the pod at the end of
terminationGracePeriodSeconds, so a long save keeps its whole window. The
manager does not restart Redis: when Redis exits, the manager exits too.`,
		RunE: runInstance,
	}

	cmd.Flags().StringVar(&dataDir, "data-dir", defaultDataDir, "Redis data directory")
	cmd.Flags().StringVar(&dbFilename, "db-filename", defaultDBFilename, "Main RDB filename to preserve during cleanup")
	cmd.Flags().StringVar(&redisConf, "redis-conf", defaultRedisConf, "Path to redis.conf")
	cmd.Flags().IntVar(&healthPort, "health-port", defaultHealthPort, "Port for health check endpoints")
	cmd.Flags().StringVar(&redisPort, "redis-port", "6379", "Redis port for health checks")
	cmd.Flags().DurationVar(&gracefulShutdownTimeout, "shutdown-timeout", 0, "Time after SIGTERM before SIGKILL, 0 leaves the timeout to the kubelet")
	cmd.Flags().DurationVar(&maxLinkDown, "max-link-down", defaultMaxLinkDown, "How long a replica stays ready after its link to the master dropped")
	cmd.Flags().StringVar(&authFile, "auth-file", "", "File that receives requirepass, masterauth and the ACL users, for redis-server to include")
	cmd.Flags().StringVar(&aclFile, "acl-users-file", "", "File with the user directives of the ACL users")

	return cmd
}

func runInstance(_ *cobra.Command, _ []string) error {
	fmt.Println("redis-instance: starting instance manager (CNPG-style)")
	fmt.Printf("redis-instance: PID %d running as process manager\n", os.Getpid())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// PID 1 must reap the orphaned child processes. The reaper also reaps Redis. It must run until the process loop
	// returns, because shutdownRedis needs it to see the Redis exit.
	reaper := newZombieReaper()
	reaperCtx, stopReaper := context.WithCancel(context.Background())
	defer stopReaper()
	go reaper.run(reaperCtx)

	cleanupErr := performStartupCleanup()
	if cleanupErr != nil {
		// Redis can start without the cleanup, so only log the error.
		fmt.Printf("redis-instance: warning: startup cleanup failed: %v\n", cleanupErr)
	}

	// The health server serves /healthz, /readyz and /status.
	redisPassword := os.Getenv("REDIS_PASSWORD")
	healthServer = NewHealthServer(healthPort, redisPort, redisPassword)
	healthServer.maxLinkDown = maxLinkDown
	healthServer.SetCleanupDone(cleanupErr == nil)
	if err := healthServer.Start(ctx); err != nil {
		// Without the health endpoints the probes fail for ever, so stop here.
		return fmt.Errorf("failed to start health server: %w", err)
	}
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := healthServer.Stop(shutdownCtx); err != nil {
			fmt.Printf("redis-instance: warning: health server stop error: %v\n", err)
		}
	}()

	return runProcessLoop(ctx, cancel, reaper)
}

// runProcessLoop starts Redis and returns when Redis exits, or after the
// shutdown on a signal. Each branch returns, so the loop does not restart
// Redis.
func runProcessLoop(ctx context.Context, _ context.CancelFunc, reaper *zombieReaper) error {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(sigChan)

	redisArgs, err := redisServerArgs()
	if err != nil {
		return err
	}

	for {
		// The reaper reaps Redis, so nothing calls redisCmd.Wait. Thus the
		// command gets no cancel: CommandContext needs Wait to stop its watch
		// goroutine, and shutdownRedis already handles ctx cancellation.
		redisCmd := exec.CommandContext(context.WithoutCancel(ctx), redisCommand, redisArgs...) // #nosec G204 G702 -- the binary sets the command, and the pod spec sets the arguments.

		redisCmd.Stdout = os.Stdout
		redisCmd.Stderr = os.Stderr
		redisCmd.Stdin = os.Stdin

		fmt.Printf("redis-instance: starting redis-server with config %s\n", redisConf)
		doneChan, err := reaper.start(redisCmd)
		if err != nil {
			return fmt.Errorf("failed to start redis-server: %w", err)
		}
		// Release replaces Wait for the process handle. Stdin, Stdout and
		// Stderr are *os.File values, so the Cmd holds no pipes and no copy
		// goroutines that Wait must close.
		defer func() { _ = redisCmd.Process.Release() }()

		redisPid := redisCmd.Process.Pid
		fmt.Printf("redis-instance: redis-server started with PID %d\n", redisPid)

		if healthServer != nil {
			healthServer.SetRedisPID(redisPid)
		}

		select {
		case sig := <-sigChan:
			fmt.Printf("redis-instance: received signal %v, initiating graceful shutdown\n", sig)
			return shutdownRedis(redisCmd, doneChan)

		case <-ctx.Done():
			fmt.Println("redis-instance: context cancelled, initiating shutdown")
			return shutdownRedis(redisCmd, doneChan)

		case err := <-doneChan:
			if err != nil {
				fmt.Printf("redis-instance: redis-server (PID %d) exited unexpectedly: %v\n", redisPid, err)

				// After a cancel, the exit is part of the shutdown.
				if ctx.Err() != nil {
					return nil
				}

				return fmt.Errorf("redis-server exited unexpectedly: %w", err)
			}
			fmt.Printf("redis-instance: redis-server (PID %d) exited cleanly\n", redisPid)
			return nil
		}
	}
}

// redisServerArgs returns the arguments of redis-server. The password is in
// no ConfigMap, so it comes from REDIS_PASSWORD. It goes into authFile and not
// into the arguments, because each process in the pod can read the arguments
// in /proc/<pid>/cmdline.
func redisServerArgs() ([]string, error) {
	args := []string{redisConf}
	password := os.Getenv("REDIS_PASSWORD")
	var users string
	if aclFile != "" {
		content, err := os.ReadFile(aclFile) // #nosec G304 -- the pod spec sets the path.
		if err != nil {
			return nil, fmt.Errorf("failed to read the ACL users file: %w", err)
		}
		users = string(content)
		if err := acl.Validate(users); err != nil {
			return nil, fmt.Errorf("ACL users file %s: %w", aclFile, err)
		}
	}
	if authFile == "" {
		// The pod template of an operator before 4.4 has no auth file.
		if password != "" {
			args = append(args, "--requirepass", password, "--masterauth", password)
		}
		return args, nil
	}
	if password == "" && users == "" {
		return args, nil
	}

	var conf strings.Builder
	conf.WriteString(users)
	if users != "" && !strings.HasSuffix(users, "\n") {
		conf.WriteString("\n")
	}
	if password != "" {
		quoted := redisQuote(password)
		fmt.Fprintf(&conf, "requirepass %s\nmasterauth %s\n", quoted, quoted)
	}
	if err := os.WriteFile(authFile, []byte(conf.String()), 0o600); err != nil {
		return nil, fmt.Errorf("failed to write the auth file: %w", err)
	}
	return append(args, "--include", authFile), nil
}

// redisQuote quotes s for a Redis configuration file. Redis reads \xHH in a
// double-quoted string, so a byte that is not printable ASCII, such as a
// newline, cannot end the directive.
func redisQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20 || c > 0x7e:
			fmt.Fprintf(&b, `\x%02x`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// shutdownRedis sends SIGTERM to Redis, and SIGKILL when Redis does not exit
// in gracefulShutdownTimeout.
func shutdownRedis(cmd *exec.Cmd, doneChan <-chan error) error {
	if cmd.Process == nil {
		return nil
	}

	pid := cmd.Process.Pid

	fmt.Printf("redis-instance: sending SIGTERM to redis-server (PID %d)\n", pid)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		fmt.Printf("redis-instance: warning: failed to send SIGTERM: %v\n", err)
	}

	// A zero timeout leaves the deadline to the kubelet, so the manager
	// waits for Redis and never cuts its save short.
	var gracefulTimeout <-chan time.Time
	if gracefulShutdownTimeout > 0 {
		gracefulTimer := time.NewTimer(gracefulShutdownTimeout)
		defer gracefulTimer.Stop()
		gracefulTimeout = gracefulTimer.C
	}

	select {
	case err := <-doneChan:
		if err != nil {
			fmt.Printf("redis-instance: redis-server exited with error during shutdown: %v\n", err)
		} else {
			fmt.Println("redis-instance: redis-server exited gracefully")
		}
		return nil

	case <-gracefulTimeout:
		fmt.Printf("redis-instance: graceful shutdown timeout (%v), sending SIGKILL\n", gracefulShutdownTimeout)
		if err := cmd.Process.Kill(); err != nil {
			fmt.Printf("redis-instance: warning: failed to send SIGKILL: %v\n", err)
		}

		maxTimer := time.NewTimer(maxShutdownTimeout - gracefulShutdownTimeout)
		defer maxTimer.Stop()

		select {
		case <-doneChan:
			fmt.Println("redis-instance: redis-server terminated after SIGKILL")
			return nil
		case <-maxTimer.C:
			return fmt.Errorf("redis-server (PID %d) did not exit after SIGKILL", pid)
		}
	}
}

// zombieReaper reaps the child processes on SIGCHLD. In a container, PID 1
// must reap the orphaned processes, or the zombie processes collect.
//
// The reaper is the only caller of wait4 in this process. wait4(-1) also
// reaps the Redis process, so a second waiter such as exec.Cmd.Wait can lose
// the Redis exit status and fail with ECHILD. Start managed processes with
// start, and do not call Wait on them.
type zombieReaper struct {
	sigChan chan os.Signal

	mu      sync.Mutex
	waiters map[int]chan error
}

// newZombieReaper subscribes to SIGCHLD before any child starts, so that
// the reaper cannot miss a child exit.
func newZombieReaper() *zombieReaper {
	r := &zombieReaper{
		sigChan: make(chan os.Signal, 1),
		waiters: make(map[int]chan error),
	}
	signal.Notify(r.sigChan, syscall.SIGCHLD)
	return r
}

// start starts cmd and returns a channel that receives its exit result.
// The lock keeps the reaper from reaping the child before its PID is known.
func (r *zombieReaper) start(cmd *exec.Cmd) (<-chan error, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	r.waiters[cmd.Process.Pid] = done
	return done, nil
}

// run reaps children on each SIGCHLD until ctx is done.
func (r *zombieReaper) run(ctx context.Context) {
	defer signal.Stop(r.sigChan)

	for {
		select {
		case <-ctx.Done():
			return
		case <-r.sigChan:
			r.reapAll()
		}
	}
}

// reapAll reaps all zombie children and sends the exit result of each
// managed process to its waiter.
func (r *zombieReaper) reapAll() {
	r.mu.Lock()
	defer r.mu.Unlock()

	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		if err == syscall.EINTR {
			continue
		}
		if pid <= 0 || err != nil {
			return
		}
		if done, ok := r.waiters[pid]; ok {
			delete(r.waiters, pid)
			done <- waitStatusError(status)
			continue
		}
		fmt.Printf("redis-instance: reaped zombie process PID %d (status: %d)\n", pid, status.ExitStatus())
	}
}

// waitStatusError returns the error that exec.Cmd.Wait gives for status.
func waitStatusError(status syscall.WaitStatus) error {
	switch {
	case status.Exited() && status.ExitStatus() == 0:
		return nil
	case status.Signaled():
		return fmt.Errorf("signal: %v", status.Signal())
	default:
		return fmt.Errorf("exit status %d", status.ExitStatus())
	}
}

// performStartupCleanup removes the temp-*.rdb files before Redis starts. A
// BGSAVE writes temp-<pid>.rdb, and after each crash during a save, one more
// such file stays until the disk is full. The scope is that of the
// rdb-tempfile-cleanup init container, so a user .rdb file stays.
func performStartupCleanup() error {
	fmt.Printf("redis-instance: performing startup cleanup in %s\n", dataDir)

	missing := false
	cleaned, totalSize, err := rdbclean.Clean(dataDir, dbFilename, rdbTempfilePrefix, false, readDir, func(e rdbclean.Event) {
		switch e.Kind {
		case rdbclean.Missing:
			missing = true
			fmt.Printf("redis-instance: data directory %s does not exist yet, skipping cleanup\n", e.Path)
		case rdbclean.InfoFailed:
			fmt.Printf("redis-instance: warning: failed to get info for %s: %v\n", e.Name, e.Err)
		case rdbclean.RemoveFailed:
			fmt.Printf("redis-instance: warning: failed to remove %s: %v\n", e.Path, e.Err)
		case rdbclean.Removed:
			fmt.Printf("redis-instance: removed stale RDB file %s (%d bytes)\n", e.Name, e.Size)
		}
	})
	if err != nil || missing {
		return err
	}

	if cleaned > 0 {
		fmt.Printf("redis-instance: cleaned up %d stale RDB file(s), freed %d bytes\n", cleaned, totalSize)
	} else {
		fmt.Println("redis-instance: no stale RDB files found")
	}

	return nil
}
