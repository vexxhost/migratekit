package nbdkit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"
)

const gracefulStopTimeout = 5 * time.Second
const startupTimeout = 10 * time.Second

type NbdkitServer struct {
	cmd      *exec.Cmd
	password string
	socket   string
	pidFile  string
	tmpDir   string
	waitDone chan struct{}
	waitErr  error
	mu       sync.Mutex
	stopped  bool
}

func redactedCommandString(cmd *exec.Cmd) string {
	if len(cmd.Args) == 0 {
		return cmd.Path
	}

	args := make([]string, len(cmd.Args))
	args[0] = cmd.Path
	if args[0] == "" {
		args[0] = cmd.Args[0]
	}
	for i, arg := range cmd.Args[1:] {
		if strings.HasPrefix(arg, "password=") {
			args[i+1] = "password=REDACTED"
		} else {
			args[i+1] = arg
		}
	}

	return strings.Join(args, " ")
}

func (s *NbdkitServer) cleanupFiles() {
	if s.socket != "" {
		_ = os.Remove(s.socket)
	}
	if s.pidFile != "" {
		_ = os.Remove(s.pidFile)
	}
	if s.tmpDir != "" {
		_ = os.RemoveAll(s.tmpDir)
	}
}

func (s *NbdkitServer) startProcess(ctx context.Context, password string) error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create nbdkit password pipe: %w", err)
	}
	defer writer.Close()

	s.cmd.Stdout = os.Stdout
	s.cmd.Stderr = os.Stderr
	s.cmd.ExtraFiles = []*os.File{reader}

	log.Debug("Running command: ", redactedCommandString(s.cmd))
	err = s.cmd.Start()
	s.cmd.ExtraFiles = nil
	_ = reader.Close()
	if err != nil {
		return fmt.Errorf("failed to start nbdkit server: %w", err)
	}

	s.waitDone = make(chan struct{})
	go func() {
		s.waitErr = s.cmd.Wait()
		close(s.waitDone)
	}()

	// Closing the writer interrupts a blocked write if nbdkit never reads FD 3.
	stop := context.AfterFunc(ctx, func() { _ = writer.Close() })
	defer stop()
	_, err = writer.WriteString(password)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return fmt.Errorf("send VMware password to nbdkit: %w", err)
	}
	return nil
}

func (s *NbdkitServer) Start(ctx context.Context) error {
	password := s.password
	s.password = ""
	if err := ctx.Err(); err != nil {
		s.cleanupFiles()
		return err
	}

	startupCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	if err := s.startProcess(startupCtx, password); err != nil {
		_ = s.Stop()
		return err
	}

	if _, err := os.Stat(s.pidFile); err == nil {
		return nil
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-startupCtx.Done():
			_ = s.Stop()
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("timeout waiting for pidfile to appear: %s", s.pidFile)
		case <-s.waitDone:
			if _, err := os.Stat(s.pidFile); err == nil {
				return nil
			}
			s.cleanupFiles()
			if s.waitErr != nil {
				return fmt.Errorf("nbdkit exited before creating pidfile %s: %w", s.pidFile, s.waitErr)
			}
			return fmt.Errorf("nbdkit exited before creating pidfile %s", s.pidFile)
		case <-ticker.C:
			if _, err := os.Stat(s.pidFile); err == nil {
				return nil
			}
		}
	}
}

func (s *NbdkitServer) Interrupt() error {
	if s.cmd == nil || s.cmd.Process == nil {
		return nil
	}
	if err := s.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("failed to stop nbdkit server: %w", err)
	}
	return nil
}

func (s *NbdkitServer) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil
	}
	s.stopped = true

	var waitErr error
	if s.cmd != nil && s.cmd.Process != nil {
		if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			if killErr := s.Interrupt(); killErr != nil {
				s.cleanupFiles()
				return killErr
			}
		}
		if s.waitDone != nil {
			select {
			case <-s.waitDone:
			case <-time.After(gracefulStopTimeout):
				if err := s.Interrupt(); err != nil {
					s.cleanupFiles()
					return err
				}
				<-s.waitDone
			}
			waitErr = s.waitErr
		}
	}

	s.cleanupFiles()

	var exitError *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitError) {
		return waitErr
	}
	return nil
}

func (s *NbdkitServer) Socket() string {
	return s.socket
}

func (s *NbdkitServer) LibNBDExportName() string {
	return fmt.Sprintf("nbd+unix:///?socket=%s", s.socket)
}
