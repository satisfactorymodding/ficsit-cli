package disk

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

var _ Disk = (*sftpDisk)(nil)

type sftpDisk struct {
	client *sftp.Client
	path   string
}

type sftpEntry struct {
	os.FileInfo
}

func (f sftpEntry) IsDir() bool {
	return f.FileInfo.IsDir()
}

func (f sftpEntry) Name() string {
	return f.FileInfo.Name()
}

func newSFTP(path string) (Disk, error) {
	u, err := url.Parse(path)
	if err != nil {
		return nil, fmt.Errorf("failed to parse sftp url: %w", err)
	}

	agentConn, err := dialAgent()
	if err != nil {
		slog.Warn("not using ssh agent", slog.Any("err", err))
	}
	if agentConn != nil {
		defer agentConn.Close()
	}

	conn, err := ssh.Dial("tcp", u.Host, &ssh.ClientConfig{
		User: u.User.Username(),
		Auth: sshAuthMethods(u, agentConn),

		// TODO Somehow use systems hosts file
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to ssh server: %w", err)
	}

	client, err := sftp.NewClient(conn)
	if err != nil {
		return nil, fmt.Errorf("failed to create sftp client: %w", err)
	}

	slog.Info("logged into sftp")

	return sftpDisk{
		path:   path,
		client: client,
	}, nil
}

func (l sftpDisk) Exists(path string) (bool, error) {
	slog.Debug("checking if file exists", slog.String("path", clean(path)), slog.String("schema", "sftp"))

	s, err := l.client.Stat(clean(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}

		return false, fmt.Errorf("failed to check if file exists: %w", err)
	}

	return s != nil, nil
}

func (l sftpDisk) Read(path string) ([]byte, error) {
	slog.Debug("reading file", slog.String("path", clean(path)), slog.String("schema", "sftp"))

	f, err := l.client.Open(clean(path))
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve path: %w", err)
	}

	defer f.Close()

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}

	return data, nil
}

func (l sftpDisk) Write(path string, data []byte) error {
	slog.Debug("writing to file", slog.String("path", clean(path)), slog.String("schema", "sftp"))

	file, err := l.client.Create(clean(path))
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}

	defer file.Close()

	if _, err = io.Copy(file, bytes.NewReader(data)); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}

	return nil
}

func (l sftpDisk) Remove(path string) error {
	slog.Debug("deleting path", slog.String("path", clean(path)), slog.String("schema", "sftp"))
	if err := l.client.Remove(clean(path)); err != nil {
		if err := l.client.RemoveAll(clean(path)); err != nil {
			return fmt.Errorf("failed to delete path: %w", err)
		}
	}

	return nil
}

func (l sftpDisk) MkDir(path string) error {
	slog.Debug("making directory", slog.String("path", clean(path)), slog.String("schema", "sftp"))

	if err := l.client.MkdirAll(clean(path)); err != nil {
		return fmt.Errorf("failed to make directory: %w", err)
	}

	return nil
}

func (l sftpDisk) ReadDir(path string) ([]Entry, error) {
	slog.Debug("reading directory", slog.String("path", clean(path)), slog.String("schema", "sftp"))

	dir, err := l.client.ReadDir(clean(path))
	if err != nil {
		return nil, fmt.Errorf("failed to list files in directory: %w", err)
	}

	entries := make([]Entry, len(dir))
	for i, entry := range dir {
		entries[i] = sftpEntry{
			FileInfo: entry,
		}
	}

	return entries, nil
}

func (l sftpDisk) Open(path string, _ int) (io.WriteCloser, error) {
	slog.Debug("opening for writing", slog.String("path", clean(path)), slog.String("schema", "sftp"))

	f, err := l.client.Create(clean(path))
	if err != nil {
		slog.Error("failed to open file", slog.Any("err", err))
	}

	return f, nil
}

// defaultKeyFiles are the private keys tried from ~/.ssh, in the order ssh tries them
var defaultKeyFiles = []string{"id_ed25519", "id_ecdsa", "id_rsa"}

// sshAuthMethods returns the auth methods for u: the password in the url if there is one,
// then public keys from the agent (if agentConn is not nil) and from the default key files
func sshAuthMethods(u *url.URL, agentConn io.ReadWriter) []ssh.AuthMethod {
	var auth []ssh.AuthMethod
	if password, ok := u.User.Password(); ok {
		auth = append(auth, ssh.Password(password))
	}

	var agentClient agent.ExtendedAgent
	if agentConn != nil {
		agentClient = agent.NewClient(agentConn)
	}
	fileSigners := loadDefaultKeys()

	// ssh tries each auth method name only once, so agent and file keys have to share one publickey method
	return append(auth, ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
		var signers []ssh.Signer
		if agentClient != nil {
			agentSigners, err := agentClient.Signers()
			if err != nil {
				slog.Warn("failed to list ssh agent keys", slog.Any("err", err))
			}
			signers = append(signers, agentSigners...)
		}
		return dedupeSigners(append(signers, fileSigners...)), nil
	}))
}

// dialAgent connects to the ssh agent at SSH_AUTH_SOCK, or on windows to the OpenSSH agent's named pipe.
// It returns nil, nil when there is no agent
func dialAgent() (io.ReadWriteCloser, error) {
	sock := os.Getenv("SSH_AUTH_SOCK")

	if runtime.GOOS == "windows" {
		if sock == "" {
			sock = `\\.\pipe\openssh-ssh-agent`
		}
		// The pipe opens like a file, and the agent protocol is request/response, so plain file I/O is enough
		f, err := os.OpenFile(sock, os.O_RDWR, 0)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, nil
			}
			return nil, fmt.Errorf("failed to open ssh agent pipe %s: %w", sock, err)
		}
		return f, nil
	}

	if sock == "" {
		return nil, nil
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to ssh agent at %s: %w", sock, err)
	}
	return conn, nil
}

// loadDefaultKeys returns signers for the unencrypted default key files in ~/.ssh
func loadDefaultKeys() []ssh.Signer {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}

	signers := make([]ssh.Signer, 0, len(defaultKeyFiles))
	for _, name := range defaultKeyFiles {
		keyPath := filepath.Join(home, ".ssh", name)
		pem, err := os.ReadFile(keyPath)
		if err != nil {
			continue
		}

		signer, err := ssh.ParsePrivateKey(pem)
		if err != nil {
			var missing *ssh.PassphraseMissingError
			if errors.As(err, &missing) {
				slog.Info("skipping passphrase-protected ssh key, add it to the ssh agent to use it", slog.String("path", keyPath))
			} else {
				slog.Warn("failed to parse ssh key", slog.String("path", keyPath), slog.Any("err", err))
			}
			continue
		}
		signers = append(signers, signer)
	}
	return signers
}

// dedupeSigners drops repeated keys, so a key that is both in the agent and on disk
// only counts once against the server's MaxAuthTries
func dedupeSigners(signers []ssh.Signer) []ssh.Signer {
	seen := make(map[string]bool, len(signers))
	unique := signers[:0]
	for _, s := range signers {
		key := string(s.PublicKey().Marshal())
		if seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, s)
	}
	return unique
}
