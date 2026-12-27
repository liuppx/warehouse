package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
)

const (
	walletMarkerName = ".warehouse-crypto.json"
	maxMarkerBytes   = 64 << 10
	// Bound the before and after images retained for rollback per request.
	maxMarkerPlanBytes = 16 << 20
)

type walletMarkerUpdate struct {
	file          string
	mode          fs.FileMode
	before, after []byte
}

func (m walletMarkerUpdate) write(data []byte) error {
	return atomicfile.WriteAll(m.file, bytes.NewReader(data), m.mode)
}

// A renamed ancestor changes the implicit wallet context of every legacy
// directory below it. Plan all changes in the private recycle tree first.
func restoreWalletDirectory(ctx context.Context, u *user.User, source, target, original string) (int64, error) {
	var updates []walletMarkerUpdate
	var delta int64
	budget := maxMarkerPlanBytes
	err := filepath.WalkDir(source, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if file == source {
			if !entry.IsDir() {
				return fmt.Errorf("invalid recycle directory")
			}
			return nil
		}
		// WalkDir never follows symlinks. A marker itself must be a regular file.
		if entry.Name() != walletMarkerName {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > maxMarkerBytes {
			return fmt.Errorf("invalid encrypted directory marker")
		}
		rel, err := filepath.Rel(source, filepath.Dir(file))
		if err != nil {
			return err
		}
		before, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		after, err := pinWalletContext(before, filepath.Join(original, rel))
		if err != nil || after == nil {
			return err
		}
		budget -= len(file) + len(before) + len(after)
		if budget < 0 {
			return fmt.Errorf("too much encrypted directory metadata to rename; restore under the original name")
		}
		delta += int64(len(after) - len(before))
		updates = append(updates, walletMarkerUpdate{file, info.Mode().Perm(), before, after})
		return nil
	})
	if err != nil {
		return 0, err
	}
	if delta > 0 {
		if err := u.CanUpload(delta); err != nil {
			return 0, err
		}
	}
	applied := 0
	for _, update := range updates {
		if err = ctx.Err(); err != nil {
			break
		}
		// A parent fsync can fail after the file has been replaced.
		applied++
		if err = update.write(update.after); err != nil {
			break
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = renameRecycleItemNoReplace(source, target)
	}
	if err == nil {
		return delta, nil
	}
	var rollback error
	for i := applied - 1; i >= 0; i-- {
		if restoreErr := updates[i].write(updates[i].before); restoreErr != nil {
			rollback = errors.Join(rollback, restoreErr)
		}
	}
	if rollback != nil {
		return 0, fmt.Errorf("restore failed (%v), could not restore original markers: %w", err, rollback)
	}
	return 0, err
}

func pinWalletContext(before []byte, original string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(before, &fields); err != nil {
		return nil, fmt.Errorf("invalid encrypted directory marker")
	}
	if string(fields["version"]) != "1" || string(fields["encrypted"]) != "true" || fields["passwordContext"] != nil {
		return nil, nil
	}
	var passwordSource string
	if json.Unmarshal(fields["passwordSource"], &passwordSource) != nil ||
		(passwordSource != "wallet" && passwordSource != "wallet+password") {
		return nil, nil
	}
	contextPath := "/" + strings.TrimPrefix(filepath.ToSlash(filepath.Clean(original)), "/")
	value, err := json.Marshal(contextPath)
	if err != nil {
		return nil, err
	}
	fields["passwordContext"] = value
	after, err := json.Marshal(fields)
	if len(after) > maxMarkerBytes {
		return nil, fmt.Errorf("updated encrypted directory marker too large")
	}
	return after, err
}
