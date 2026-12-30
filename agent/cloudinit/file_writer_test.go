// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package cloudinit_test

import (
	"io/fs"
	"os"
	"path"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/superbrothers/cluster-api-provider-bringyourownhost/agent/cloudinit"
)

var _ = Describe("FileWriter", func() {

	var (
		workDir string
		err     error
	)

	BeforeEach(func() {
		workDir, err = os.MkdirTemp("", "file_writer_ut")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		err := os.RemoveAll(workDir)
		Expect(err).NotTo(HaveOccurred())
	})

	It("Should create a directory if it does not exists", func() {
		err := cloudinit.FileWriter{}.MkdirIfNotExists(workDir)
		Expect(err).NotTo(HaveOccurred())
	})

	It("Should not create a directory if it already exists", func() {
		err := cloudinit.FileWriter{}.MkdirIfNotExists(workDir)
		Expect(err).NotTo(HaveOccurred())

		err = cloudinit.FileWriter{}.MkdirIfNotExists(workDir)
		Expect(err).NotTo(HaveOccurred())
	})

	It("Should create and write to file", func() {
		filePermission := 0777
		file := cloudinit.Files{
			Path:        path.Join(workDir, "file1.txt"),
			Encoding:    "",
			Owner:       "",
			Permissions: strconv.FormatInt(int64(filePermission), 8),
			Content:     "some-content",
			Append:      false,
		}

		err := cloudinit.FileWriter{}.MkdirIfNotExists(workDir)
		Expect(err).NotTo(HaveOccurred())

		err = cloudinit.FileWriter{}.WriteToFile(&file)
		Expect(err).NotTo(HaveOccurred())

		buffer, err := os.ReadFile(file.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(buffer)).To(Equal(file.Content))

		stats, err := os.Stat(file.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(stats.Mode()).To(Equal(fs.FileMode(filePermission)))

	})

	It("Should append content to file when append mode is enabled", func() {
		fileOriginContent := "some-file-content-1"
		file := cloudinit.Files{
			Path:        path.Join(workDir, "file3.txt"),
			Encoding:    "",
			Owner:       "",
			Permissions: "",
			Content:     "some-content-2",
			Append:      true,
		}

		err := cloudinit.FileWriter{}.MkdirIfNotExists(workDir)
		Expect(err).NotTo(HaveOccurred())

		err = os.WriteFile(file.Path, []byte(fileOriginContent), 0644)
		Expect(err).NotTo(HaveOccurred())

		err = cloudinit.FileWriter{}.WriteToFile(&file)
		Expect(err).NotTo(HaveOccurred())

		buffer, err := os.ReadFile(file.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(buffer)).To(Equal(fileOriginContent + file.Content))

	})

	It("should return error with invalid owner format", func() {
		file := cloudinit.Files{
			Path:        path.Join(workDir, "file1.txt"),
			Encoding:    "",
			Owner:       "root",
			Permissions: "",
			Content:     "some-content",
			Append:      false,
		}

		err := cloudinit.FileWriter{}.MkdirIfNotExists(workDir)
		Expect(err).NotTo(HaveOccurred())

		err = cloudinit.FileWriter{}.WriteToFile(&file)
		Expect(err).To(MatchError("invalid owner format 'root'"))
	})

	It("should return error with unknown owner", func() {
		file := cloudinit.Files{
			Path:        path.Join(workDir, "file1.txt"),
			Encoding:    "",
			Owner:       "some:random",
			Permissions: "",
			Content:     "some-content",
			Append:      false,
		}

		err := cloudinit.FileWriter{}.MkdirIfNotExists(workDir)
		Expect(err).NotTo(HaveOccurred())

		err = cloudinit.FileWriter{}.WriteToFile(&file)
		Expect(err).To(MatchError("Error Lookup user some: user: unknown user some"))
	})

	It("should create a file with 0600 permissions and leave no temporary files", func() {
		file := cloudinit.Files{
			Path:        path.Join(workDir, "ca.key"),
			Permissions: "0600",
			Content:     "secret-key-material",
			Append:      false,
		}

		Expect(cloudinit.FileWriter{}.WriteToFile(&file)).To(Succeed())

		buffer, err := os.ReadFile(file.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(buffer)).To(Equal(file.Content))

		stats, err := os.Stat(file.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(stats.Mode().Perm()).To(Equal(fs.FileMode(0600)))

		entries, err := os.ReadDir(workDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Name()).To(Equal("ca.key"))
	})

	It("should truncate an existing longer file when overwriting with shorter content", func() {
		filePath := path.Join(workDir, "overwrite.txt")
		Expect(os.WriteFile(filePath, []byte("very-long-existing-content-that-must-be-truncated"), 0600)).To(Succeed())

		file := cloudinit.Files{
			Path:        filePath,
			Permissions: "",
			Content:     "short",
			Append:      false,
		}

		Expect(cloudinit.FileWriter{}.WriteToFile(&file)).To(Succeed())

		buffer, err := os.ReadFile(filePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(buffer)).To(Equal("short"))

		stats, err := os.Stat(filePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(stats.Mode().Perm()).To(Equal(fs.FileMode(0600)))
	})

	It("should create a new file with requested permissions when append mode is enabled", func() {
		file := cloudinit.Files{
			Path:        path.Join(workDir, "append-new.txt"),
			Permissions: "0600",
			Content:     "appended-line\n",
			Append:      true,
		}

		Expect(cloudinit.FileWriter{}.WriteToFile(&file)).To(Succeed())

		buffer, err := os.ReadFile(file.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(buffer)).To(Equal(file.Content))

		stats, err := os.Stat(file.Path)
		Expect(err).NotTo(HaveOccurred())
		Expect(stats.Mode().Perm()).To(Equal(fs.FileMode(0600)))
	})

	It("should not modify an existing file or leave temp files when permissions are invalid", func() {
		filePath := path.Join(workDir, "existing.txt")
		Expect(os.WriteFile(filePath, []byte("original-content"), 0600)).To(Succeed())

		file := cloudinit.Files{
			Path:        filePath,
			Permissions: "not-octal",
			Content:     "new-content",
			Append:      false,
		}

		err := cloudinit.FileWriter{}.WriteToFile(&file)
		Expect(err).To(HaveOccurred())

		buffer, err := os.ReadFile(filePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(buffer)).To(Equal("original-content"))

		entries, err := os.ReadDir(workDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(1))
	})
})
