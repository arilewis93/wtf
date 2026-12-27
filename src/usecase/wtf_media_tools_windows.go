package usecase

import "os/exec"

// killWithChildren leaves the default on Windows: only the program itself is killed.
func killWithChildren(*exec.Cmd) {}
