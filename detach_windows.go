package main

import "os/exec"

func detach(*exec.Cmd) {}

// processAlive is not implemented here: keys are then kept until the daemon stops.
func processAlive(int) bool { return true }
