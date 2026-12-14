package console

import (
	"fmt"
	"io"
	"net/url"
	"regexp"
	"time"
)

const (
	dbCleanupPath = "/api/delDBByName"
	dbCleanupRisk = "Sealos deletes by name. A same-name replacement after the identity check could be deleted because the server does not enforce a UID precondition."
)

var temporaryRestoreName = regexp.MustCompile(`^sh-dr-[0-9a-f]{12,44}$`)

type temporaryDBIdentity struct {
	target    string
	uid       string
	source    string
	backupUID string
}

func (s *Session) cleanupDBRestore(expected temporaryDBIdentity, execute bool, wait time.Duration, stderr io.Writer) (Object, error) {
	if execute {
		// Announce the server-side limitation before sending any delete request.
		_, _ = fmt.Fprintln(stderr, dbCleanupRisk)
	}
	db, err := s.confirmTemporaryDB(expected)
	if err != nil {
		return nil, err
	}
	path := dbCleanupPath + "?name=" + url.QueryEscape(expected.target)
	plan := db.restoreSummary(s.Namespace)
	plan["operation"], plan["method"], plan["path"] = "db.backup.cleanup", "DELETE", path
	plan["executed"], plan["risk"] = false, dbCleanupRisk
	plan["statusBeforeDelete"] = plan["status"]
	delete(plan, "status")
	if !execute {
		plan["state"] = "preview"
		return plan, nil
	}

	_, deleteErr := s.Provider("dbprovider", "DELETE", path, nil, true)
	if deleteErr != nil {
		observed, err := s.dbCleanupStatus(expected)
		if err != nil {
			observed = "unverified"
		}
		return nil, fail("CLEANUP_UNCERTAIN", "Delete did not return success for %q (%s). Console inventory: %s. No delete retry sent.",
			expected.target, publicFailure(deleteErr).Code, observed)
	}

	end := time.Now().Add(wait)
	for {
		observed, err := s.dbCleanupStatus(expected)
		if err != nil {
			return nil, fail("WRITE_UNVERIFIED", "Delete was accepted for %q, but Console inventory could not be checked. No delete retry sent.", expected.target)
		}
		switch observed {
		case "different-uid-present":
			return nil, fail("IDENTITY_MISMATCH", "A different UID is now visible under %q. Inspect the instance. No delete retry sent.", expected.target)
		case "absent-from-inventory":
			plan["executed"], plan["state"] = true, observed
			return plan, nil
		}
		if wait == 0 {
			plan["executed"], plan["state"] = true, observed
			return plan, nil
		}
		if !time.Now().Before(end) {
			return nil, fail("WAIT_TIMEOUT", "The original UID for %q is still visible after delete was accepted. No delete retry sent.", expected.target)
		}
		sleepUntil(end)
	}
}

func (s *Session) dbCleanupStatus(expected temporaryDBIdentity) (string, error) {
	// Console detail can return a generic business error when an instance is
	// gone. Use the list endpoint's absence signal and compare its UID if found.
	var rows []struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	}
	if err := s.readDBBackupAPI("/api/getDBList", &rows); err != nil {
		return "", err
	}
	state := "absent-from-inventory"
	for _, row := range rows {
		if row.Name == "" || row.ID == "" {
			return "", fail("PROTOCOL", "Database inventory did not identify all instances.")
		}
		if row.Name != expected.target {
			continue
		}
		if state != "absent-from-inventory" {
			return "", fail("PROTOCOL", "Database inventory has a duplicate cleanup target.")
		}
		state = "different-uid-present"
		if row.ID == expected.uid {
			state = "original-uid-still-visible"
		}
	}
	return state, nil
}
