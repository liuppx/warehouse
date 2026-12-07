package service

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func (s *StorageReplica) writeSnapshot(ctx context.Context, out io.Writer, ownerID, directory string) error {
	root, err := os.OpenRoot(s.cfg.WebDAV.Directory)
	if err != nil {
		return err
	}
	defer root.Close()

	archive := tar.NewWriter(out)
	if err := archive.WriteHeader(&tar.Header{Name: "assets/", Mode: 0o700, Typeflag: tar.TypeDir}); err != nil {
		return err
	}
	if err := appendSnapshotTree(ctx, archive, root, directory, "assets", true); err != nil {
		return err
	}
	if err := archive.WriteHeader(&tar.Header{Name: "recycle/", Mode: 0o700, Typeflag: tar.TypeDir}); err != nil {
		return err
	}
	items, err := s.recycle.recycleRepo.GetByUserID(ctx, ownerID)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		info, err := root.Lstat(".recycle")
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("invalid recycle directory")
		}
	}
	for _, item := range items {
		file, err := s.recycle.findRecyclePath(item)
		if err != nil {
			return fmt.Errorf("resolve recycle item %q: %w", item.Hash, err)
		}
		if filepath.Dir(file) != s.recycle.getRecycleDir() {
			return fmt.Errorf("invalid recycle path for item %q", item.Hash)
		}
		name := filepath.Base(file)
		if err := appendSnapshotTree(ctx, archive, root, ".recycle/"+name, "recycle/"+name, false); err != nil {
			return err
		}
	}
	return archive.Close()
}

func appendSnapshotTree(ctx context.Context, archive *tar.Writer, root *os.Root, source, destination string, skipRoot bool) error {
	info, err := root.Lstat(source)
	if skipRoot && errors.Is(err, fs.ErrNotExist) {
		// An assigned user may not yet have accessed their storage.
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || skipRoot && !info.IsDir() {
		return fmt.Errorf("unsupported snapshot source %q", source)
	}
	return fs.WalkDir(root.FS(), source, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if file == source && skipRoot {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported snapshot entry %q", file)
		}
		name := destination
		if file != source {
			name = path.Join(destination, strings.TrimPrefix(file, source+"/"))
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = name
		if info.IsDir() {
			header.Name += "/"
			return archive.WriteHeader(header)
		}
		input, err := root.Open(file)
		if err != nil {
			return err
		}
		defer input.Close()
		if err := archive.WriteHeader(header); err != nil {
			return err
		}
		_, err = io.Copy(archive, input)
		return err
	})
}
