// Copyright 2022 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package registration

import (
	"fmt"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func getMockFile(prettyName, id, versionID string) ([]byte, error) {
	out := fmt.Sprintf(`NAME="Ubuntu"
VERSION="26.04.1 LTS (Resolute Raccoon)"
ID=%s
ID_LIKE=debian
PRETTY_NAME="%s"
VERSION_ID="%s"
HOME_URL="https://www.ubuntu.com/"
SUPPORT_URL="https://help.ubuntu.com/"
BUG_REPORT_URL="https://bugs.launchpad.net/ubuntu/"
PRIVACY_POLICY_URL="https://www.ubuntu.com/legal/terms-and-policies/privacy-policy"
VERSION_CODENAME=resolute
UBUNTU_CODENAME=resolute`, id, prettyName, versionID)
	return []byte(out), nil
}

var _ = Describe("Host Registrar Tests", func() {
	Context("When the OS is detected", func() {
		It("Should return the os-release fields for os following /etc/os-release", func() {
			osRel, err := getOSRelease(func(string) ([]byte, error) {
				return getMockFile("Ubuntu 26.04.1 LTS", "ubuntu", "26.04")
			})
			Expect(err).ShouldNot(HaveOccurred())
			Expect(osRel).To(Equal(osRelease{
				prettyName: "Ubuntu 26.04.1 LTS",
				id:         "ubuntu",
				versionID:  "26.04",
			}))
		})

		It("Should return the os-release fields for os following /usr/lib/os-release", func() {
			osRel, err := getOSRelease(func(releaseFile string) ([]byte, error) {
				if releaseFile == "/etc/os-release" {
					return nil, os.ErrNotExist
				}
				return getMockFile("Clear Linux Initramfs", "clear-linux-os", "42000")
			})
			Expect(err).ShouldNot(HaveOccurred())
			Expect(osRel).To(Equal(osRelease{
				prettyName: "Clear Linux Initramfs",
				id:         "clear-linux-os",
				versionID:  "42000",
			}))
		})

		It("Should handle single quotes, double-quote escapes, comments, and repeated keys", func() {
			content := `# comment line
# ID=ignored
PRETTY_NAME="Custom \"OS\" \\ \$1"
ID='debian'
VERSION_ID='13'
ID="ubuntu"
VERSION_ID=24.04
`
			osRel, err := getOSRelease(func(string) ([]byte, error) { return []byte(content), nil })
			Expect(err).ShouldNot(HaveOccurred())
			Expect(osRel).To(Equal(osRelease{
				prettyName: `Custom "OS" \ $1`,
				id:         "ubuntu",
				versionID:  "24.04",
			}))
		})

		It("Should not match keys that only contain ID or PRETTY_NAME as a substring", func() {
			content := `ID_LIKE=debian
MY_PRETTY_NAME="Not This"
MY_VERSION_ID="99.99"
`
			osRel, err := getOSRelease(func(string) ([]byte, error) { return []byte(content), nil })
			Expect(err).ShouldNot(HaveOccurred())
			Expect(osRel).To(Equal(osRelease{
				prettyName: "Unknown",
				id:         "",
				versionID:  "",
			}))
		})

		It("Should not error with real os-release", func() {
			_, err := getOSRelease(os.ReadFile)
			Expect(err).ShouldNot(HaveOccurred())
		})
	})

	Context("When the os-release file is missing", func() {
		It("Should return error", func() {
			_, err := getOSRelease(func(string) ([]byte, error) {
				return nil, os.ErrNotExist
			})
			Expect(err).To(MatchError("error opening file: file does not exist"))
		})
	})

	Context("When the os-release does not contain PRETTY_NAME", func() {
		It("Should return Unknown as operating system image and empty ID and VERSION_ID", func() {
			osRel, err := getOSRelease(func(string) ([]byte, error) { return []byte("some_file_without_PRETTY_NAME"), nil })
			Expect(err).ShouldNot(HaveOccurred())
			Expect(osRel).To(Equal(osRelease{
				prettyName: "Unknown",
				id:         "",
				versionID:  "",
			}))
		})
	})
})
