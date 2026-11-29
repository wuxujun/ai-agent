package main

import (
	"fmt"
	"strings"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/policy"
	"github.com/wuxujun/ai-agent/internal/store"
)

func serviceProtectedPaths(cfg *config.Config) ([]string, error) {
	directory, err := store.SQLiteDataDirectory(cfg.Store.Type, cfg.Store.DSN)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, path := range []string{directory, cfg.Brain.Root, cfg.Log.Directory} {
		if strings.TrimSpace(path) == "" {
			continue
		}
		real, err := policy.CanonicalPath(path)
		if err != nil {
			return nil, fmt.Errorf("resolve service data directory: %w", err)
		}
		paths = append(paths, real)
	}
	return paths, nil
}

func prepareServiceProtection(cfg *config.Config) (func(), error) {
	paths, err := serviceProtectedPaths(cfg)
	if err != nil {
		return nil, err
	}
	protection, err := policy.NewProtectedPaths(paths)
	if err != nil {
		return nil, err
	}
	for tenantID, tenant := range cfg.API.Tenants {
		if root := strings.TrimSpace(tenant.WorkspaceRoot); root != "" {
			if err := protection.ValidateWorkspace(root); err != nil {
				return nil, fmt.Errorf("api tenant %q workspace_root: %w", tenantID, err)
			}
		}
	}
	return protection.Install, nil
}

func configureServiceProtection(cfg *config.Config) (func(), error) {
	_, err := prepareServiceProtection(cfg)
	if err != nil {
		return nil, err
	}
	paths, err := serviceProtectedPaths(cfg)
	if err != nil {
		return nil, err
	}
	if err := policy.SetProtectedPaths(paths); err != nil {
		return nil, err
	}
	return config.RegisterReloadPreparer("service data paths", prepareServiceProtection), nil
}
