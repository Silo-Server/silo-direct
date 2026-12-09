package conformance

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	nodeKeyFile    = "node.key"
	enrollmentFile = "enrollment.json"
	// reuseMargin is the lease a stored enrollment must still have to be used again.
	reuseMargin = 5 * time.Minute
)

// stored is the enrollment file: the ticket, when it ends and the connection path it
// was made for.
type stored struct {
	Enrollment
	ConnectionPath string `json:"connection_path"`
}

// openState reads the node key and the stored enrollment from dir, and makes the key
// on the first call. The key is 32 bytes as hex in node.key.
func openState(dir string) (key []byte, e stored, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, e, errors.New("the state folder cannot be made")
	}
	raw, err := os.ReadFile(filepath.Join(dir, nodeKeyFile))
	switch {
	case err == nil:
		key, err = hex.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil || len(key) != 32 {
			return nil, e, errors.New("the state folder holds a node key that is not 32 bytes of hex")
		}
	case errors.Is(err, fs.ErrNotExist):
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, e, fmt.Errorf("make node key: %w", err)
		}
		if err := os.WriteFile(filepath.Join(dir, nodeKeyFile), []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
			return nil, e, errors.New("the node key cannot be stored")
		}
	default:
		return nil, e, errors.New("the node key cannot be read")
	}
	raw, err = os.ReadFile(filepath.Join(dir, enrollmentFile))
	switch {
	case err == nil:
		// A stored enrollment that does not read is ignored: the run enrolls again.
		if json.Unmarshal(raw, &e) != nil {
			e = stored{}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, e, errors.New("the enrollment cannot be read")
	}
	return key, e, nil
}

// usable reports whether the stored enrollment can carry a run now: it has a ticket,
// at least reuseMargin of lease and the connection path the run asks for.
func (s stored) usable(connectionPath string, now time.Time) bool {
	return s.Ticket != "" && s.ConnectionPath == connectionPath && s.ExpiresAt.Sub(now) >= reuseMargin
}

func saveEnrollment(dir string, s stored) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, enrollmentFile), append(b, '\n'), 0o600); err != nil {
		return errors.New("the enrollment cannot be stored")
	}
	return nil
}
