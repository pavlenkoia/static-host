package publication

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
)

const ownerQuota int64 = 5 << 30

const formActionPrefix = "/.well-known/static-host-form"

func (s *Service) siteLock(id string) *sync.RWMutex {
	s.locksMu.Lock()
	defer s.locksMu.Unlock()
	lock := s.locks[id]
	if lock == nil {
		lock = &sync.RWMutex{}
		s.locks[id] = lock
	}
	return lock
}
func syncTree(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			dirs = append(dirs, name)
			return nil
		}
		if !entry.Type().IsRegular() {
			return failure("invalid_archive")
		}
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		err = f.Sync()
		if e := f.Close(); err == nil {
			err = e
		}
		return err
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err = syncDir(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}
func syncDir(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func validIdempotency(key string) bool {
	if len(key) < 1 || len(key) > 128 {
		return false
	}
	for _, r := range key {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._:-", r)) {
			return false
		}
	}
	return true
}

type publishCheck struct {
	site                    Site
	format                  string
	size, files, otherBytes int64
	replay                  bool
}

func formsRecipientDigest(uploadID, email string) (string, error) {
	if email == "" {
		return "", nil
	}
	if len(email) > 254 || strings.IndexFunc(email, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return "", failure("invalid_forms_recipient_email")
	}
	address, err := mail.ParseAddress(email)
	at := strings.LastIndexByte(email, '@')
	if err != nil || address.Address != email || address.Name != "" || at <= 0 || at == len(email)-1 {
		return "", failure("invalid_forms_recipient_email")
	}
	hash := sha256.Sum256([]byte(uploadID + "\x00" + email))
	return hex.EncodeToString(hash[:]), nil
}

// checkPublish requires s.mu. A replay returns the recorded snapshot, never staging.
func (s *Service) checkPublish(ctx context.Context, identity Identity, siteID, uploadID string, expectedGeneration int64, idempotencyKey, digest string) (publishCheck, error) {
	if !s.keyValid(ctx, identity) {
		return publishCheck{}, failure("invalid_request")
	}
	site, err := s.Get(ctx, identity.OwnerID, siteID)
	if err != nil {
		return publishCheck{}, err
	}
	var existingSite, existingUpload, resultJSON, existingDigest string
	var existingGeneration int64
	err = s.db.QueryRowContext(ctx, `SELECT site_id,upload_id,expected_generation,result_json,forms_recipient_digest
		FROM publish_requests WHERE owner_id=? AND idempotency_key=?`, identity.OwnerID, idempotencyKey).
		Scan(&existingSite, &existingUpload, &existingGeneration, &resultJSON, &existingDigest)
	if err == nil {
		if existingSite != siteID || existingUpload != uploadID || existingGeneration != expectedGeneration || existingDigest != digest {
			return publishCheck{}, failure("idempotency_conflict")
		}
		var previous Site
		if err = json.Unmarshal([]byte(resultJSON), &previous); err != nil {
			return publishCheck{}, err
		}
		return publishCheck{site: previous, replay: true}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return publishCheck{}, err
	}
	var state, key, uploadedSite, dir, format string
	var owner, expires, gen, size, files int64
	err = s.db.QueryRowContext(ctx, `SELECT site_id,owner_id,key_id,state,expires_at,expected_generation,
		COALESCE(dir,''),size_bytes,file_count,format FROM uploads WHERE id=?`, uploadID).
		Scan(&uploadedSite, &owner, &key, &state, &expires, &gen, &dir, &size, &files, &format)
	if errors.Is(err, sql.ErrNoRows) {
		return publishCheck{}, failure("upload_not_ready")
	}
	if err != nil {
		return publishCheck{}, err
	}
	if owner != identity.OwnerID || key != identity.KeyID || uploadedSite != siteID {
		return publishCheck{}, failure("upload_not_ready")
	}
	if state == "expired" || expires <= s.now().Unix() {
		return publishCheck{}, failure("upload_expired")
	}
	if state != "ready" || dir != uploadID {
		return publishCheck{}, failure("upload_not_ready")
	}
	if gen != expectedGeneration || site.Generation != expectedGeneration {
		return publishCheck{}, failure("generation_conflict")
	}
	var total int64
	if err = s.db.QueryRowContext(ctx, "SELECT COALESCE(sum(size_bytes),0) FROM sites WHERE owner_id=? AND deleted_at IS NULL", identity.OwnerID).Scan(&total); err != nil {
		return publishCheck{}, err
	}
	otherBytes := total - site.SizeBytes
	if otherBytes+size > ownerQuota {
		return publishCheck{}, failure("quota_exceeded")
	}
	if !s.freeSpace(storageReserve) {
		return publishCheck{}, failure("storage_full")
	}
	return publishCheck{site: site, format: format, size: size, files: files, otherBytes: otherBytes}, nil
}

func (s *Service) Publish(ctx context.Context, identity Identity, siteID, uploadID string, expectedGeneration int64, idempotencyKey, formsRecipientEmail string) (Site, error) {
	if !validIdempotency(idempotencyKey) || !validStorageID(uploadID) || expectedGeneration < 0 {
		return Site{}, failure("invalid_request")
	}
	digest, err := formsRecipientDigest(uploadID, formsRecipientEmail)
	if err != nil {
		return Site{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	check, err := s.checkPublish(ctx, identity, siteID, uploadID, expectedGeneration, idempotencyKey, digest)
	if err != nil || check.replay {
		return check.site, err
	}
	staging := filepath.Join(s.dataDir, "sites", "staging", uploadID)
	forms, err := compileSiteForms(staging, check.format)
	if err != nil {
		return Site{}, err
	}
	var tokens []string
	if forms != nil {
		if formsRecipientEmail == "" {
			return Site{}, failure("forms_recipient_required")
		}
		var enabled bool
		err = s.db.QueryRowContext(ctx, "SELECT enabled FROM forms_mail_settings WHERE id=1").Scan(&enabled)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Site{}, failure("service_unavailable")
		}
		if !enabled {
			return Site{}, failure("forms_mail_not_configured")
		}
		tokens = make([]string, len(forms.schemas))
		actions := make(map[string]string, len(forms.schemas))
		for i, schema := range forms.schemas {
			token, err := randomID()
			if err != nil {
				return Site{}, failure("service_unavailable")
			}
			tokens[i] = token
			actions[schema.ID] = check.site.URL + formActionPrefix + "/" + token
		}
		delta, largest := forms.setActions(actions)
		check.size += delta
		if check.size > maxExpandedBytes {
			return Site{}, failure("invalid_site_forms")
		}
		if check.otherBytes+check.size > ownerQuota {
			return Site{}, failure("quota_exceeded")
		}
		if !s.freeSpace(storageReserve + largest) {
			return Site{}, failure("storage_full")
		}
	}
	content := filepath.Join(s.dataDir, "sites", "content", uploadID)
	if err = syncTree(staging); err != nil {
		return Site{}, err
	}
	if s.failpoint != nil {
		s.failpoint("before_rename")
	}
	if err = os.Rename(staging, content); err != nil {
		return Site{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(content)
			_, _ = s.db.Exec("UPDATE uploads SET state='failed',error_code='upload_interrupted' WHERE id=? AND state='ready'", uploadID)
		}
	}()
	if s.failpoint != nil {
		s.failpoint("after_rename")
	}
	if forms != nil {
		if err = forms.rewrite(content); err != nil {
			return Site{}, err
		}
	}
	if err = syncDir(filepath.Dir(staging)); err != nil {
		return Site{}, err
	}
	if err = syncDir(filepath.Dir(content)); err != nil {
		return Site{}, err
	}
	lock := s.siteLock(siteID)
	lock.Lock()
	defer lock.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Site{}, err
	}
	defer tx.Rollback()
	var old sql.NullString
	var current int64
	if err = tx.QueryRowContext(ctx, "SELECT current_dir,generation FROM sites WHERE id=? AND owner_id=? AND deleted_at IS NULL", siteID, identity.OwnerID).Scan(&old, &current); err != nil {
		return Site{}, err
	}
	if current != expectedGeneration {
		return Site{}, failure("generation_conflict")
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM site_form_actions WHERE site_id=?", siteID); err != nil {
		return Site{}, failure("service_unavailable")
	}
	if forms != nil {
		for i, schema := range forms.schemas {
			payload, err := json.Marshal(schema)
			if err != nil {
				return Site{}, failure("service_unavailable")
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO site_form_actions(token,site_id,content_dir,recipient_email,schema_json)
				VALUES(?,?,?,?,?)`, tokens[i], siteID, uploadID, formsRecipientEmail, string(payload))
			if err != nil {
				return Site{}, failure("service_unavailable")
			}
		}
	}
	site, size, files := check.site, check.size, check.files
	site.Generation++
	site.Status = "published"
	site.SizeBytes = size
	site.FileCount = files
	site.UpdatedAt = s.now().Unix()
	site.Upload = nil
	payload, err := json.Marshal(site)
	if err != nil {
		return Site{}, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE sites SET current_dir=?,generation=?,size_bytes=?,file_count=?,updated_at=? WHERE id=?", uploadID, site.Generation, size, files, site.UpdatedAt, siteID); err != nil {
		return Site{}, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE uploads SET state='published' WHERE id=?", uploadID); err != nil {
		return Site{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO publish_requests
		(owner_id,idempotency_key,site_id,upload_id,expected_generation,result_json,forms_recipient_digest)
		VALUES(?,?,?,?,?,?,?)`, identity.OwnerID, idempotencyKey, siteID, uploadID, expectedGeneration, string(payload), digest); err != nil {
		return Site{}, err
	}
	if err = tx.Commit(); err != nil {
		return Site{}, err
	}
	committed = true
	if s.failpoint != nil {
		s.failpoint("after_commit")
	}
	if old.Valid && validStorageID(old.String) {
		if err = os.RemoveAll(filepath.Join(s.dataDir, "sites", "content", old.String)); err != nil {
			log.Print("publication cleanup failed for old content")
		}
	}
	return site, nil
}
func (s *Service) Delete(ctx context.Context, ownerID int64, siteID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock := s.siteLock(siteID)
	lock.Lock()
	defer lock.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var dir sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT current_dir FROM sites WHERE id=? AND owner_id=? AND deleted_at IS NULL", siteID, ownerID).Scan(&dir)
	if errors.Is(err, sql.ErrNoRows) {
		return failure("site_not_found")
	}
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id FROM uploads WHERE site_id=? AND state IN ('pending','ready')", siteID)
	if err != nil {
		return err
	}
	var staging []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		if validStorageID(id) {
			staging = append(staging, id)
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE sites SET deleted_at=?,current_dir=NULL,size_bytes=0,file_count=0 WHERE id=?", s.now().Unix(), siteID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE uploads SET state='failed',error_code='site_not_found' WHERE site_id=? AND state IN ('pending','ready')", siteID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM domains WHERE site_id=?", siteID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM publish_requests WHERE site_id=?", siteID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM site_form_actions WHERE site_id=?", siteID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if dir.Valid && validStorageID(dir.String) {
		if err = os.RemoveAll(filepath.Join(s.dataDir, "sites", "content", dir.String)); err != nil {
			log.Print("publication cleanup failed for deleted content")
		}
	}
	for _, id := range staging {
		if err = os.RemoveAll(filepath.Join(s.dataDir, "sites", "staging", id)); err != nil {
			log.Print("publication cleanup failed for deleted staging")
		}
		if err = os.Remove(filepath.Join(s.dataDir, "sites", "staging", id+".archive")); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Print("publication cleanup failed for deleted archive")
		}
	}
	return nil
}
