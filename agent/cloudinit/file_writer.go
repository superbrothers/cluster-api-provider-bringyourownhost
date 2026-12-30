// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package cloudinit

import (
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/pkg/errors"
)

const (
	filePermission     = 0644
	tempFilePermission = 0600
	dirPermission      = 0744
)

//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6 -generate

//counterfeiter:generate . IFileWriter
type IFileWriter interface {
	MkdirIfNotExists(string) error
	WriteToFile(*Files) error
}

// FileWriter default implementation of IFileWriter
type FileWriter struct {
}

// MkdirIfNotExists creates the directory if it does not exist already
func (w FileWriter) MkdirIfNotExists(dirName string) error {
	_, err := os.Stat(dirName)

	if os.IsNotExist(err) {
		return os.MkdirAll(dirName, dirPermission)
	}

	if err != nil {
		return err
	}
	return nil
}

type fileOwner struct {
	uid int
	gid int
	set bool
}

// WriteToFile writes contents to file with appropriate permissions
// as provided in the write_files directive of cloud-config file
func (w FileWriter) WriteToFile(file *Files) error {
	mode, hasPerm, err := parseFilePermission(file.Permissions)
	if err != nil {
		return err
	}

	owner, err := parseFileOwner(file.Owner)
	if err != nil {
		return err
	}

	if file.Append {
		return appendToFile(file.Path, file.Content, mode, hasPerm, owner)
	}

	return writeFileAtomically(file.Path, file.Content, mode, hasPerm, owner)
}

func parseFilePermission(permissions string) (fs.FileMode, bool, error) {
	if permissions == "" {
		return 0, false, nil
	}
	const (
		base    = 8
		bitSize = 32
	)
	fileMode, err := strconv.ParseUint(permissions, base, bitSize)
	if err != nil {
		return 0, false, errors.Wrap(err, fmt.Sprintf("Error parse the file permission %s", permissions))
	}
	return fs.FileMode(fileMode), true, nil
}

func parseFileOwner(ownerSpec string) (fileOwner, error) {
	if ownerSpec == "" {
		return fileOwner{}, nil
	}
	const (
		base           = 10
		bitSize        = 32
		ownerFormatLen = 2
	)
	parts := strings.Split(ownerSpec, ":")
	if len(parts) != ownerFormatLen {
		return fileOwner{}, fmt.Errorf("invalid owner format '%s'", ownerSpec)
	}

	userInfo, err := user.Lookup(parts[0])
	if err != nil {
		return fileOwner{}, errors.Wrap(err, fmt.Sprintf("Error Lookup user %s", parts[0]))
	}

	uid, err := strconv.ParseUint(userInfo.Uid, base, bitSize)
	if err != nil {
		return fileOwner{}, errors.Wrap(err, fmt.Sprintf("Error convert uid %s", userInfo.Uid))
	}

	gid, err := strconv.ParseUint(userInfo.Gid, base, bitSize)
	if err != nil {
		return fileOwner{}, errors.Wrap(err, fmt.Sprintf("Error convert gid %s", userInfo.Gid))
	}

	return fileOwner{uid: int(uid), gid: int(gid), set: true}, nil
}

func writeFileAtomically(filePath, content string, mode fs.FileMode, hasPerm bool, owner fileOwner) error {
	targetMode := fs.FileMode(filePermission)
	if hasPerm {
		targetMode = mode
	} else if stats, err := os.Stat(filePath); err == nil {
		targetMode = stats.Mode().Perm()
	}

	// os.CreateTemp creates the temporary file with mode 0600, so secret
	// contents are never exposed with wider permissions before chmod.
	tmpFile, err := os.CreateTemp(filepath.Dir(filePath), ".byoh-write-files-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if writeErr := writeAndFinalizeFile(tmpFile, content, targetMode, true, owner); writeErr != nil {
		return writeErr
	}

	if renameErr := os.Rename(tmpPath, filePath); renameErr != nil {
		return renameErr
	}
	cleanup = false
	return nil
}

func appendToFile(filePath, content string, mode fs.FileMode, hasPerm bool, owner fileOwner) error {
	_, statErr := os.Stat(filePath)
	existed := statErr == nil

	f, err := os.OpenFile(filePath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, tempFilePermission) //nolint:gosec // File path comes from cluster bootstrap write_files configuration.
	if err != nil {
		return err
	}

	applyMode := hasPerm || !existed
	targetMode := mode
	if !hasPerm {
		targetMode = fs.FileMode(filePermission)
	}

	return writeAndFinalizeFile(f, content, targetMode, applyMode, owner)
}

func writeAndFinalizeFile(f *os.File, content string, mode fs.FileMode, applyMode bool, owner fileOwner) error {
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	if _, err := f.WriteString(content); err != nil {
		return err
	}

	if applyMode {
		if err := f.Chmod(mode); err != nil {
			return err
		}
	}

	if owner.set {
		if err := f.Chown(owner.uid, owner.gid); err != nil {
			return err
		}
	}

	if err := f.Sync(); err != nil {
		return err
	}

	closed = true
	return f.Close()
}
