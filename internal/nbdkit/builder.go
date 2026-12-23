package nbdkit

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
)

type CompressionMethod string

const (
	NoCompression     CompressionMethod = "none"
	ZlibCompression   CompressionMethod = "zlib"
	FastLzCompression CompressionMethod = "fastlz"
	SkipzCompression  CompressionMethod = "skipz"
)

type NbdkitBuilder struct {
	server      string
	username    string
	password    string
	thumbprint  string
	vm          string
	snapshot    string
	filename    string
	compression CompressionMethod
}

func NewNbdkitBuilder() *NbdkitBuilder {
	return &NbdkitBuilder{}
}

func (b *NbdkitBuilder) Server(server string) *NbdkitBuilder {
	b.server = server
	return b
}

func (b *NbdkitBuilder) Username(username string) *NbdkitBuilder {
	b.username = username
	return b
}

func (b *NbdkitBuilder) Password(password string) *NbdkitBuilder {
	b.password = password
	return b
}

func (b *NbdkitBuilder) Thumbprint(thumbprint string) *NbdkitBuilder {
	b.thumbprint = thumbprint
	return b
}

func (b *NbdkitBuilder) VirtualMachine(vm string) *NbdkitBuilder {
	b.vm = vm
	return b
}

func (b *NbdkitBuilder) Snapshot(snapshot string) *NbdkitBuilder {
	b.snapshot = snapshot
	return b
}

func (b *NbdkitBuilder) Filename(filename string) *NbdkitBuilder {
	b.filename = filename
	return b
}

func (b *NbdkitBuilder) Compression(method CompressionMethod) *NbdkitBuilder {
	b.compression = method
	return b
}

func (b *NbdkitBuilder) Build() (*NbdkitServer, error) {
	// nbdkit reads one line from the descriptor and passes it to VDDK as a C string.
	if strings.ContainsAny(b.password, "\n\x00") {
		return nil, fmt.Errorf("VMware password cannot contain a newline or NUL byte")
	}

	tmp, err := os.MkdirTemp("", "migratekit-")
	if err != nil {
		return nil, err
	}

	socket := fmt.Sprintf("%s/nbdkit.sock", tmp)
	pidFile := fmt.Sprintf("%s/nbdkit.pid", tmp)

	cmd := exec.Command(
		"nbdkit",
		"--exit-with-parent",
		"--readonly",
		"--foreground",
		fmt.Sprintf("--unix=%s", socket),
		fmt.Sprintf("--pidfile=%s", pidFile),
		"vddk",
		fmt.Sprintf("server=%s", b.server),
		fmt.Sprintf("user=%s", b.username),
		"password=-3", // Start passes the pipe as the first ExtraFiles entry.
		fmt.Sprintf("thumbprint=%s", b.thumbprint),
		fmt.Sprintf("compression=%s", b.compression),
		fmt.Sprintf("vm=moref=%s", b.vm),
		fmt.Sprintf("snapshot=%s", b.snapshot),
		"transports=file:nbdssl:nbd",
		b.filename,
	)
	env := os.Environ()
	if b.password != "" {
		// The caller may have exported the same password before passing it to MigrateKit.
		env = slices.DeleteFunc(env, func(entry string) bool {
			_, value, _ := strings.Cut(entry, "=")
			return value == b.password
		})
	}
	cmd.Env = append(env, "LD_LIBRARY_PATH=/usr/lib64/vmware-vix-disklib/lib64")

	return &NbdkitServer{
		cmd:      cmd,
		password: b.password,
		socket:   socket,
		pidFile:  pidFile,
		tmpDir:   tmp,
	}, nil
}
