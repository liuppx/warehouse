package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/atomicfile"
)

// Older wallet directories used the path as their password context without
// recording it in the marker. Pin it while the directory is still private in
// the recycle bin so another client can never see it under the wrong context.
func restoreWalletDirectory(u *user.User, source, target, original string) (int64, error) {
	move := func() (int64, error) {
		return 0, renameRecycleItemNoReplace(source, target)
	}
	dir, err := os.Lstat(source)
	if err != nil {
		return 0, err
	}
	if !dir.IsDir() {
		return 0, fmt.Errorf("invalid recycle directory")
	}
	marker := filepath.Join(source, ".warehouse-crypto.json")
	info, err := os.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return move()
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return 0, fmt.Errorf("invalid encrypted directory marker")
	}
	before, err := os.ReadFile(marker)
	if err != nil {
		return 0, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(before, &fields); err != nil {
		return 0, fmt.Errorf("invalid encrypted directory marker")
	}
	if string(fields["version"]) != "1" || string(fields["encrypted"]) != "true" || fields["passwordContext"] != nil {
		return move()
	}
	var passwordSource string
	if json.Unmarshal(fields["passwordSource"], &passwordSource) != nil ||
		(passwordSource != "wallet" && passwordSource != "wallet+password") {
		return move()
	}
	contextPath := "/" + strings.TrimPrefix(filepath.ToSlash(filepath.Clean(original)), "/")
	fields["passwordContext"], err = json.Marshal(contextPath)
	if err != nil {
		return 0, err
	}
	after, err := json.Marshal(fields)
	if err != nil {
		return 0, err
	}
	delta := int64(len(after) - len(before))
	if delta > 0 {
		if err := u.CanUpload(delta); err != nil {
			return 0, err
		}
	}
	write := func(data []byte) error {
		return atomicfile.WriteAll(marker, bytes.NewReader(data), info.Mode().Perm())
	}
	if err := write(after); err != nil {
		return 0, err
	}
	if err := renameRecycleItemNoReplace(source, target); err != nil {
		if rollback := write(before); rollback != nil {
			return 0, fmt.Errorf("restore failed (%v), could not restore original marker: %w", err, rollback)
		}
		return 0, err
	}
	return delta, nil
}
