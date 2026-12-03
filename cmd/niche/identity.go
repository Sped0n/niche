package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"syscall"
)

const (
	defaultProcessID = 10001
	runtimeDir       = "/run/niche"
)

func applyProcessIdentity(prepareStorage bool) error {
	currentUID, currentGID := os.Geteuid(), os.Getegid()
	uid, gid := currentUID, currentGID
	if currentUID == 0 {
		uid, gid = defaultProcessID, defaultProcessID
	}
	uid, err := readProcessID("PUID", uid)
	if err != nil {
		return err
	}
	gid, err = readProcessID("PGID", gid)
	if err != nil {
		return err
	}
	if currentUID != 0 {
		if uid != currentUID || gid != currentGID {
			return errors.New("PUID/PGID must match the container user when started without root")
		}
		return nil
	}

	if prepareStorage {
		for _, path := range []string{runtimeDir, stateDir, siloDataDir} {
			if err := prepareOwnedDirectory(path, uid, gid); err != nil {
				return fmt.Errorf("prepare %s: %w", path, err)
			}
		}
	}
	// These syscall wrappers apply the change across all Go runtime threads.
	if err := syscall.Setgroups(nil); err != nil {
		return fmt.Errorf("clear supplementary groups: %w", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("set GID %d: %w", gid, err)
	}
	if err := syscall.Setuid(uid); err != nil {
		return fmt.Errorf("set UID %d: %w", uid, err)
	}
	return nil
}

func readProcessID(name string, fallback int) (int, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	id, err := strconv.ParseUint(value, 10, 31)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("%s must be an integer between 1 and 2147483647", name)
	}
	return int(id), nil
}

func prepareOwnedDirectory(path string, uid, gid int) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	// Mounted storage is untrusted. Do not follow symlinks or chown by path.
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if int(stat.Uid) == uid && int(stat.Gid) == gid {
		return nil
	}
	names, err := dir.Readdirnames(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(names) != 0 {
		return fmt.Errorf("not empty and owned by %d:%d, not %d:%d; ownership was not changed", stat.Uid, stat.Gid, uid, gid)
	}
	return dir.Chown(uid, gid)
}
