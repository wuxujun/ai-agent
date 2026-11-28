package main

import (
	"errors"
	"github.com/wuxujun/ai-agent/internal/logger"
	"os"
	"testing"
)

func validateGinMode(mode string, underTest bool) error {
	if mode == "test" && !underTest {
		return errors.New("GIN_MODE=test is forbidden outside go test")
	}
	return nil
}

func checkGinMode() error {
	err := validateGinMode(os.Getenv("GIN_MODE"), testing.Testing())
	if err != nil {
		logger.Component("server").Error("refusing startup", "error", err)
	}
	return err
}
