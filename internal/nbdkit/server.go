package nbdkit

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

type NbdkitServer struct {
	cmd     *exec.Cmd
	socket  string
	pidFile string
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

func (s *NbdkitServer) Start() error {
	s.cmd.Stdout = os.Stdout
	s.cmd.Stderr = os.Stderr

	log.Debug("Running command: ", redactedCommandString(s.cmd))
	if err := s.cmd.Start(); err != nil {
		return fmt.Errorf("failed to start nbdkit server: %w", err)
	}

	pidFileTimeout := time.After(10 * time.Second)
	tick := time.Tick(100 * time.Millisecond)

	for {
		select {
		case <-pidFileTimeout:
			s.cmd.Process.Kill()
			s.cmd.Wait()
			return fmt.Errorf("timeout waiting for pidfile to appear: %s", s.pidFile)
		case <-tick:
			if _, err := os.Stat(s.pidFile); err == nil {
				return nil
			}
		}
	}
}

func (s *NbdkitServer) Interrupt() error {
	if s.cmd.Process == nil {
		return nil
	}
	if err := s.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("failed to stop nbdkit server: %w", err)
	}
	return nil
}

func (s *NbdkitServer) Stop() error {
	if err := s.Interrupt(); err != nil {
		return err
	}
	if s.cmd.Process != nil && s.cmd.ProcessState == nil {
		var exitError *exec.ExitError
		if err := s.cmd.Wait(); err != nil && !errors.As(err, &exitError) {
			return err
		}
	}

	os.Remove(s.socket)
	os.Remove(s.pidFile)
	return nil
}

func (s *NbdkitServer) Socket() string {
	return s.socket
}

func (s *NbdkitServer) LibNBDExportName() string {
	return fmt.Sprintf("nbd+unix:///?socket=%s", s.socket)
}
