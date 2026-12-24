//go:build !unix

package build

import "os/exec"

func configureGitProcessGroup(_ *exec.Cmd) {}
