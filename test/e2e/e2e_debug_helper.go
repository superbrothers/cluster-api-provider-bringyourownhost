// Copyright 2021 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"

	"github.com/docker/docker/api/types"
)

const (
	// DefaultFileMode the default file mode of files created for tests
	DefaultFileMode fs.FileMode = 0777
)

// WriteDockerLog redirects the docker logs to the given file
func WriteDockerLog(output types.HijackedResponse, outputFile string) *os.File {
	s := make(chan string)
	e := make(chan error)
	buf := bufio.NewReader(output.Reader)
	f, err := os.OpenFile(outputFile, os.O_CREATE|os.O_WRONLY, DefaultFileMode)
	if err != nil {
		Showf("OpenFile %s failed, Get err %v", outputFile, err)
		return nil
	}

	go func() {
		for {
			line, _, err := buf.ReadLine()
			if err != nil {
				// will be quit by this err: read unix @->/run/docker.sock: use of closed network connection
				e <- err
				break
			} else {
				s <- string(line)
			}
		}
	}()

	go func() {
		for {
			select {
			case line := <-s:
				_, err2 := f.WriteString(line + "\n")
				if err2 != nil {
					Showf("Write String to file failed, err2=%v", err2)
				}
				_ = f.Sync()
			case err := <-e:
				// Please ignore this error if you see it in output
				Showf("Get err %v", err)
				return
			}
		}
	}()

	return f
}

// Showf prints formatted string to stdout
func Showf(format string, a ...interface{}) {
	fmt.Printf(format, a...)
	fmt.Printf("\n")
}

// ShowFileContent prints to stdout the content of the given file
func ShowFileContent(fileName string) {
	content, err := os.ReadFile(fileName)
	if err != nil {
		Showf("ioutil.ReadFile %s return failed: Get err %v", fileName, err)
		return
	}

	Showf("######################Start: Content of %s##################", fileName)
	Showf("%s", string(content))
	Showf("######################End: Content of %s##################", fileName)
}

// ExecuteShellScript executes the given shell script with KUBECONFIG set to the
// given kubeconfig, and shows the script and its output.
func ExecuteShellScript(kubeconfigPath, script string) {
	Showf("#######################Start: script##################")
	Showf("%s", script)
	Showf("######################End: script##################")
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-x", "-c", script)
	cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath)
	output, err := cmd.Output()
	if err != nil {
		Showf("executing the script failed: Get err %v, output: %s", err, output)
		return
	}
	Showf("#######################Start: execute result##################")
	Showf("%s", string(output))
	Showf("######################End: execute result##################")
}

// ShowInfo shows the pods of the management cluster whose kubeconfig is given,
// the logs of the agents and the log of the manager of BYOH. It runs kubectl
// without files of its own, as the tests of other working trees on the same
// machine may run at the same time.
func ShowInfo(kubeconfigPath string, allAgentLogFiles []string) {
	// show the status of all pods
	ExecuteShellScript(kubeconfigPath, "kubectl get pods --all-namespaces")

	// show the agent log
	for _, agentLogFile := range allAgentLogFiles {
		ShowFileContent(agentLogFile)
	}

	// show byoh-controller-manager logs
	ExecuteShellScript(kubeconfigPath, strings.Join([]string{
		"podNamespace=`kubectl get pods --all-namespaces | grep byoh-controller-manager | awk '{print $1}'`",
		"podName=`kubectl get pods --all-namespaces | grep byoh-controller-manager | awk '{print $2}'`",
		"kubectl logs -n ${podNamespace} ${podName} -c manager",
	}, "\n"))
}
