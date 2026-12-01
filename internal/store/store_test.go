package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenAndReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var id int
	if err := db.QueryRow(`SELECT id FROM users`).Scan(&id); err != nil || id != 1 {
		t.Fatalf("owner id %d: %v", id, err)
	}
	info, err := os.Stat(filepath.Join(dir, "static-host.db"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("database permissions: %v %v", info, err)
	}
	if _, err := db.Exec(`PRAGMA user_version=9`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = sql.Open("sqlite", filepath.Join(dir, "static-host.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if newer, err := Open(dir); err == nil {
		newer.Close()
		t.Fatal("accepted newer schema")
	}
}

func TestMigrationV1(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "static-host.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE users(id INTEGER PRIMARY KEY CHECK(id=1), login TEXT NOT NULL UNIQUE, password_hash TEXT NOT NULL);
CREATE TABLE agent_keys(id TEXT PRIMARY KEY, owner_id INTEGER NOT NULL REFERENCES users(id), name TEXT NOT NULL, token_hash BLOB NOT NULL UNIQUE, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, revoked_at INTEGER);
CREATE TABLE sessions(token_hash BLOB PRIMARY KEY, owner_id INTEGER NOT NULL REFERENCES users(id), csrf_token TEXT NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL);
INSERT INTO users VALUES(1,'admin','hash'); INSERT INTO sessions VALUES(x'01',1,'csrf',1,20);
INSERT INTO agent_keys VALUES('active',1,'old',x'02',1,20,NULL),('revoked',1,'old2',x'03',2,30,5);
PRAGMA user_version=1;`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, count int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 8 {
		t.Fatal(version, err)
	}
	if err = db.QueryRow("SELECT count(*) FROM agent_keys WHERE token_ciphertext IS NULL AND ((id='active' AND token_hash=x'02' AND expires_at=20 AND revoked_at IS NULL) OR (id='revoked' AND token_hash=x'03' AND expires_at=30 AND revoked_at=5))").Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	if err = db.QueryRow("SELECT count(*) FROM sessions WHERE csrf_token='csrf'").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if err = db.QueryRow("SELECT count(*) FROM users WHERE id=1").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if _, err = db.Exec("SELECT login FROM users"); err == nil {
		t.Fatal("legacy login column remains")
	}
	if _, err = db.Exec("SELECT password_hash FROM users"); err == nil {
		t.Fatal("legacy password hash column remains")
	}
}

func TestMigrationV5PreservesDataAndReopens(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "static-host.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE users(id INTEGER PRIMARY KEY CHECK(id=1), login TEXT NOT NULL UNIQUE, password_hash TEXT NOT NULL);
CREATE TABLE sites(id TEXT PRIMARY KEY, owner_id INTEGER NOT NULL REFERENCES users(id), name TEXT NOT NULL, generation INTEGER NOT NULL DEFAULT 0, current_dir TEXT, size_bytes INTEGER NOT NULL DEFAULT 0, file_count INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, deleted_at INTEGER, slug TEXT);
CREATE UNIQUE INDEX sites_slug ON sites(slug);
CREATE TABLE publish_requests(owner_id INTEGER NOT NULL REFERENCES users(id), idempotency_key TEXT NOT NULL, site_id TEXT NOT NULL REFERENCES sites(id), upload_id TEXT NOT NULL, expected_generation INTEGER NOT NULL, result_json TEXT NOT NULL, PRIMARY KEY(owner_id,idempotency_key));
INSERT INTO users VALUES(1,'admin','hash');
INSERT INTO sites(id,owner_id,name,created_at,updated_at) VALUES('site',1,'kept',10,20);
INSERT INTO publish_requests VALUES(1,'legacy','site','upload',0,'{}');
PRAGMA user_version=5;`)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var version, count int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 8 {
		t.Fatalf("schema version %d: %v", version, err)
	}
	if err = db.QueryRow("SELECT count(*) FROM sites WHERE id='site' AND name='kept' AND created_at=10").Scan(&count); err != nil || count != 1 {
		t.Fatalf("v5 site not preserved: count %d: %v", count, err)
	}
	var digest, result string
	if err = db.QueryRow("SELECT forms_recipient_digest,result_json FROM publish_requests WHERE idempotency_key='legacy'").Scan(&digest, &result); err != nil || digest != "" || result != "{}" {
		t.Fatalf("legacy replay not preserved: digest %q, result %q: %v", digest, result, err)
	}
	if err = db.QueryRow("SELECT count(*) FROM domains").Scan(&count); err != nil || count != 0 {
		t.Fatalf("new domains table count %d: %v", count, err)
	}
	for _, table := range []string{"forms_mail_settings", "site_form_actions"} {
		if err = db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s: expected no inferred settings or bindings, count %d: %v", table, count, err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(dir)
	if err != nil {
		t.Fatalf("reopening migrated database: %v", err)
	}
	defer db.Close()
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 8 {
		t.Fatalf("reopened schema version %d: %v", version, err)
	}
}

func TestMigrationV5RollsBackOnFailure(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "static-host.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE users(id INTEGER PRIMARY KEY CHECK(id=1), login TEXT NOT NULL UNIQUE, password_hash TEXT NOT NULL);
CREATE TABLE sites(id TEXT PRIMARY KEY, owner_id INTEGER NOT NULL REFERENCES users(id), name TEXT NOT NULL, generation INTEGER NOT NULL DEFAULT 0, current_dir TEXT, size_bytes INTEGER NOT NULL DEFAULT 0, file_count INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, deleted_at INTEGER, slug TEXT);
CREATE UNIQUE INDEX sites_slug ON sites(slug);
CREATE TABLE domains(existing INTEGER);
PRAGMA user_version=5;`)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite", filepath.Join(dir, "static-host.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err = initialize(db); err == nil {
		t.Fatal("expected migration failure")
	}
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 5 {
		t.Fatalf("failed migration changed schema version to %d: %v", version, err)
	}
	var columns int
	if err = db.QueryRow("SELECT count(*) FROM pragma_table_info('domains')").Scan(&columns); err != nil || columns != 1 {
		t.Fatalf("partial domains migration left %d columns: %v", columns, err)
	}
	db.Close()
}

func TestMigrationV2PreservesEncryptedKeys(t *testing.T) {

	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "static-host.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE users(id INTEGER PRIMARY KEY CHECK(id=1), login TEXT NOT NULL UNIQUE, password_hash TEXT NOT NULL);
CREATE TABLE agent_keys(id TEXT PRIMARY KEY, owner_id INTEGER NOT NULL REFERENCES users(id), name TEXT NOT NULL, token_hash BLOB NOT NULL UNIQUE, created_at INTEGER NOT NULL, expires_at INTEGER, revoked_at INTEGER, token_ciphertext BLOB);
CREATE TABLE sessions(token_hash BLOB PRIMARY KEY, owner_id INTEGER NOT NULL REFERENCES users(id), csrf_token TEXT NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL);
INSERT INTO users VALUES(1,'admin','legacy-secret-hash');
INSERT INTO agent_keys VALUES('saved',1,'saved key',x'0102',10,NULL,20,x'030405');
PRAGMA user_version=2;`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var id, name string
	var tokenHash, ciphertext []byte
	var created int64
	var expires, revoked sql.NullInt64
	if err = db.QueryRow("SELECT id,name,token_hash,created_at,expires_at,revoked_at,token_ciphertext FROM agent_keys").Scan(&id, &name, &tokenHash, &created, &expires, &revoked, &ciphertext); err != nil {
		t.Fatal(err)
	}
	if id != "saved" || name != "saved key" || string(tokenHash) != "\x01\x02" || created != 10 || expires.Valid || !revoked.Valid || revoked.Int64 != 20 || string(ciphertext) != "\x03\x04\x05" {
		t.Fatalf("key data changed: %q %q %x %d %+v %+v %x", id, name, tokenHash, created, expires, revoked, ciphertext)
	}
	var count int
	if err = db.QueryRow("SELECT count(*) FROM users WHERE id=1").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if _, err = db.Exec("SELECT password_hash FROM users"); err == nil {
		t.Fatal("legacy password hash column remains")
	}
}

func TestMigrationV3PreservesKeys(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "static-host.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE users(id INTEGER PRIMARY KEY CHECK(id=1));
CREATE TABLE agent_keys(id TEXT PRIMARY KEY, owner_id INTEGER NOT NULL REFERENCES users(id), name TEXT NOT NULL, token_hash BLOB NOT NULL UNIQUE, created_at INTEGER NOT NULL, expires_at INTEGER, revoked_at INTEGER, token_ciphertext BLOB);
CREATE TABLE sessions(token_hash BLOB PRIMARY KEY, owner_id INTEGER NOT NULL REFERENCES users(id), csrf_token TEXT NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL);
INSERT INTO users VALUES(1);
INSERT INTO agent_keys VALUES('key',1,'name',x'0102',10,NULL,NULL,x'0304');
PRAGMA user_version=3;`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, count int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 8 {
		t.Fatal(version, err)
	}
	if err = db.QueryRow("SELECT count(*) FROM agent_keys WHERE id='key' AND token_hash=x'0102' AND token_ciphertext=x'0304'").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestMigrationV7PreservesFormsReplay(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "static-host.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE sites(id TEXT PRIMARY KEY);
CREATE TABLE publish_requests(owner_id INTEGER NOT NULL, idempotency_key TEXT NOT NULL, site_id TEXT NOT NULL REFERENCES sites(id), upload_id TEXT NOT NULL, expected_generation INTEGER NOT NULL, result_json TEXT NOT NULL, forms_recipient_digest TEXT NOT NULL DEFAULT '', PRIMARY KEY(owner_id,idempotency_key));
INSERT INTO sites VALUES('site');
INSERT INTO publish_requests VALUES(1,'forms-replay','site','upload',1,'{"generation":2}','existing-digest');
PRAGMA user_version=7;`)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 8 {
		t.Fatalf("schema version %d: %v", version, err)
	}
	var digest, result string
	if err = db.QueryRow("SELECT forms_recipient_digest,result_json FROM publish_requests WHERE idempotency_key='forms-replay'").Scan(&digest, &result); err != nil || digest != "existing-digest" || result != `{"generation":2}` {
		t.Fatalf("forms replay not preserved: digest %q, result %q: %v", digest, result, err)
	}
}
