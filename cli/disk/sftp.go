package disk

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"sync"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

var _ Disk = (*sftpDisk)(nil)

type sftpDisk struct {
	url  *url.URL
	mu   sync.Mutex
	conn *sftpConnection
}

type sftpConnection struct {
	client *sftp.Client
	ssh    *ssh.Client
	done   chan struct{}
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

	disk := &sftpDisk{url: u}
	if _, err := disk.getConnection(nil); err != nil {
		return nil, err
	}
	return disk, nil
}

func (l *sftpDisk) getConnection(failed *sftpConnection) (*sftpConnection, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.conn != nil && l.conn != failed {
		select {
		case <-l.conn.done:
		default:
			return l.conn, nil
		}
	}
	if l.conn != nil {
		_ = l.conn.ssh.Close()
		l.conn = nil
	}

	u := l.url
	password, ok := u.User.Password()
	var auth []ssh.AuthMethod
	if ok {
		auth = append(auth, ssh.Password(password))
	}

	conn, err := ssh.Dial("tcp", u.Host, &ssh.ClientConfig{
		User: u.User.Username(),
		Auth: auth,

		// TODO Somehow use systems hosts file
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to ssh server: %w", err)
	}

	client, err := sftp.NewClient(conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to create sftp client: %w", err)
	}

	slog.Info("logged into sftp")

	current := &sftpConnection{client: client, ssh: conn, done: make(chan struct{})}
	l.conn = current
	go func() {
		_ = current.client.Wait()
		close(current.done)
		_ = current.ssh.Close()
	}()
	return current, nil
}

// Retry read-only operations once if the connection drops after it was acquired.
func sftpRead[T any](l *sftpDisk, read func(*sftp.Client) (T, error)) (T, error) {
	var zero T
	conn, err := l.getConnection(nil)
	if err != nil {
		return zero, err
	}
	result, err := read(conn.client)
	if !errors.Is(err, sftp.ErrSSHFxConnectionLost) && !errors.Is(err, sftp.ErrSSHFxNoConnection) {
		return result, err
	}
	conn, err = l.getConnection(conn)
	if err != nil {
		return zero, err
	}
	return read(conn.client)
}

func (l *sftpDisk) Exists(path string) (bool, error) {
	slog.Debug("checking if file exists", slog.String("path", clean(path)), slog.String("schema", "sftp"))
	info, err := sftpRead(l, func(client *sftp.Client) (os.FileInfo, error) {
		return client.Stat(clean(path))
	})
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to check if file exists: %w", err)
	}
	return info != nil, nil
}

func (l *sftpDisk) Read(path string) ([]byte, error) {
	slog.Debug("reading file", slog.String("path", clean(path)), slog.String("schema", "sftp"))
	return sftpRead(l, func(client *sftp.Client) ([]byte, error) {
		file, err := client.Open(clean(path))
		if err != nil {
			return nil, fmt.Errorf("failed to retrieve path: %w", err)
		}
		defer file.Close()

		data, err := io.ReadAll(file)
		if err != nil {
			return nil, fmt.Errorf("failed to read file: %w", err)
		}
		return data, nil
	})
}

func (l *sftpDisk) Write(path string, data []byte) error {
	slog.Debug("writing to file", slog.String("path", clean(path)), slog.String("schema", "sftp"))
	conn, err := l.getConnection(nil)
	if err != nil {
		return err
	}
	file, err := conn.client.Create(clean(path))
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}
	if _, err := io.Copy(file, bytes.NewReader(data)); err != nil {
		_ = file.Close()
		return fmt.Errorf("failed to write file: %w", err)
	}
	return file.Close()
}

func (l *sftpDisk) Remove(path string) error {
	slog.Debug("deleting path", slog.String("path", clean(path)), slog.String("schema", "sftp"))
	conn, err := l.getConnection(nil)
	if err != nil {
		return err
	}
	if err := conn.client.Remove(clean(path)); err != nil {
		if err := conn.client.RemoveAll(clean(path)); err != nil {
			return fmt.Errorf("failed to delete path: %w", err)
		}
	}
	return nil
}

func (l *sftpDisk) MkDir(path string) error {
	slog.Debug("making directory", slog.String("path", clean(path)), slog.String("schema", "sftp"))
	conn, err := l.getConnection(nil)
	if err != nil {
		return err
	}
	if err := conn.client.MkdirAll(clean(path)); err != nil {
		return fmt.Errorf("failed to make directory: %w", err)
	}
	return nil
}

func (l *sftpDisk) ReadDir(path string) ([]Entry, error) {
	slog.Debug("reading directory", slog.String("path", clean(path)), slog.String("schema", "sftp"))
	dir, err := sftpRead(l, func(client *sftp.Client) ([]os.FileInfo, error) {
		return client.ReadDir(clean(path))
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list files in directory: %w", err)
	}
	entries := make([]Entry, len(dir))
	for i, entry := range dir {
		entries[i] = sftpEntry{FileInfo: entry}
	}
	return entries, nil
}

func (l *sftpDisk) Open(path string, _ int) (io.WriteCloser, error) {
	slog.Debug("opening for writing", slog.String("path", clean(path)), slog.String("schema", "sftp"))
	conn, err := l.getConnection(nil)
	if err != nil {
		return nil, err
	}
	file, err := conn.client.Create(clean(path))
	if err != nil {
		return nil, fmt.Errorf("failed to open file: %w", err)
	}
	return file, nil
}
