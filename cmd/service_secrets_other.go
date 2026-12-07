//go:build !linux

package cmd

func protectServiceSecrets() bool { return false }
