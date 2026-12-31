package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/keys"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"
)

const keyLifecycleLockTimeout = 30 * time.Second

func runKeysCLI(cfg config.Config, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: auth-server keys {provision|rotate|prune|emergency-rotate|finalize} --operation-id ID --kind KIND")
		return 2
	}
	command := args[0]
	operationID, kind := "", ""
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--operation-id":
			i++
			if i < len(args) {
				operationID = strings.TrimSpace(args[i])
			}
		case "--kind":
			i++
			if i < len(args) {
				kind = strings.TrimSpace(args[i])
			}
		default:
			fmt.Fprintf(os.Stderr, "unknown argument: %s\n", args[i])
			return 2
		}
	}
	switch command {
	case "provision", "rotate", "prune", "emergency-rotate", "finalize":
	default:
		fmt.Fprintf(os.Stderr, "unknown keys command: %s\n", command)
		return 2
	}
	if operationID == "" || kind == "" {
		fmt.Fprintln(os.Stderr, "--operation-id and --kind are required")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db, err := store.Open(ctx, store.Options{
		DSN:          cfg.DatabaseURL,
		MaxOpenConns: cfg.DatabaseMaxOpenConns,
		MaxIdleConns: cfg.DatabaseMaxIdleConns,
		LockMaxConns: cfg.DatabaseLockMaxConns,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "auth-server keys:", err)
		return 1
	}
	defer func() { _ = db.Close() }()
	if err := db.Startup(ctx, nil); err != nil {
		fmt.Fprintln(os.Stderr, "auth-server keys startup:", err)
		return 1
	}
	lease, err := db.AcquireLock(ctx, store.LockClassMaintenance, store.KeyKeyLifecycle, keyLifecycleLockTimeout, false)
	if err != nil {
		if errors.Is(err, store.ErrLockBusy) || errors.Is(err, store.ErrLockReserveExhausted) || errors.Is(err, context.DeadlineExceeded) {
			fmt.Fprintln(os.Stderr, "auth-server keys: key lifecycle lock busy; another key operation is in progress")
			return 1
		}
		fmt.Fprintln(os.Stderr, "auth-server keys:", err)
		return 1
	}
	defer func() { _ = lease.Release() }()
	if err := executeKeyOperation(ctx, db, cfg, command, operationID, kind); err != nil {
		fmt.Fprintln(os.Stderr, "auth-server keys:", err)
		return 1
	}
	return 0
}

func executeKeyOperation(ctx context.Context, db *store.Store, cfg config.Config, command, operationID, kind string) error {
	dir := cfg.KeyDir
	if command == "provision" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create key directory: %w", err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("secure key directory: %w", err)
		}
	}
	if command == "finalize" {
		return finalizeKeyOperation(ctx, db, dir, operationID, kind)
	}
	// Mutating commands require the cycle's operation marker to be present or
	// create it on first entry.
	marker, markerErr := keys.ReadPendingOperation(dir)
	switch {
	case markerErr == nil:
		if marker.OperationID != operationID || marker.Kind != kind {
			return fmt.Errorf("pending operation %s (%s) conflicts with %s (%s); resolve before continuing", marker.OperationID, marker.Kind, operationID, kind)
		}
	case os.IsNotExist(markerErr):
		if err := keys.WritePendingOperation(dir, keys.PendingOperation{OperationID: operationID, Kind: kind, Stage: "validating"}); err != nil {
			return err
		}
	default:
		return markerErr
	}
	if command != "provision" {
		if err := keys.CheckReferencedFiles(dir); err != nil {
			return fmt.Errorf("key directory integrity check failed (restore the key archive; no regeneration): %w", err)
		}
	}
	if err := keys.CleanupStale(dir); err != nil {
		return err
	}
	manager, err := keys.OpenForCLI(dir, command == "provision")
	if err != nil {
		return err
	}
	lastID, lastKind := manager.LastOperation()
	committed := lastID == operationID && lastKind == kind
	now, err := db.Now(ctx)
	if err != nil {
		return err
	}
	cursor := keys.PendingOperation{OperationID: operationID, Kind: kind, Stage: "validating"}
	switch command {
	case "provision":
		if !committed {
			if err := manager.MarkOperation(operationID, kind); err != nil {
				return err
			}
		}
		cursor.Stage = "provisioned"
	case "rotate":
		if !committed {
			maxTTL := settings.Maximum("access_ttl_seconds")
			if capability := settings.Maximum("capability_max_ttl_seconds"); capability > maxTTL {
				maxTTL = capability
			}
			skew := settings.Maximum("clock_skew_seconds")
			retiresAt := now + int64(maxTTL) + int64(skew) + 300
			if _, err := manager.RotateForOperation(now, retiresAt, operationID, kind); err != nil {
				return err
			}
		}
		cursor.Stage = "rotated"
	case "prune":
		if !committed {
			if _, err := manager.PruneForOperation(now, operationID, kind); err != nil {
				return err
			}
		}
		cursor.Stage = "pruned"
	case "emergency-rotate":
		if !committed {
			if _, _, err := manager.EmergencyRotateForOperation(now, operationID, kind); err != nil {
				return err
			}
		}
		cursor.Stage = "keys-retired"
		if _, _, err := db.CompleteEmergencyKeyOperation(ctx, operationID, kind); err != nil {
			return err
		}
		cursor.Stage = "revoked"
	default:
		return fmt.Errorf("unsupported command %s", command)
	}
	if err := keys.WritePendingOperation(dir, cursor); err != nil {
		return err
	}
	return keys.CleanupStale(dir)
}

func finalizeKeyOperation(ctx context.Context, db *store.Store, dir, operationID, kind string) error {
	marker, err := keys.ReadPendingOperation(dir)
	if err != nil {
		return fmt.Errorf("finalize requires a pending operation marker: %w", err)
	}
	if marker.OperationID != operationID || marker.Kind != kind {
		return fmt.Errorf("pending operation %s (%s) conflicts with finalize %s (%s)", marker.OperationID, marker.Kind, operationID, kind)
	}
	if err := keys.CheckReferencedFiles(dir); err != nil {
		return err
	}
	manager, err := keys.OpenForCLI(dir, false)
	if err != nil {
		return err
	}
	lastID, lastKind := manager.LastOperation()
	if lastID != operationID || lastKind != kind {
		return fmt.Errorf("metadata lastOperationId=%q kind=%q does not match finalize %s (%s)", lastID, lastKind, operationID, kind)
	}
	if strings.Contains(kind, "emergency") {
		committed, err := db.EmergencyKeyOperationCommitted(ctx, operationID)
		if err != nil {
			return err
		}
		if !committed {
			return errors.New("emergency rotation revocation row is not committed; rerun emergency-rotate before finalize")
		}
	}
	if err := keys.RemovePendingOperation(dir); err != nil {
		return err
	}
	return keys.CleanupStale(dir)
}
