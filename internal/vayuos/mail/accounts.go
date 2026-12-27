// SPDX-License-Identifier: Apache-2.0

package mail

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Mail account roles. A role decides which console the holder may open, and one
// role, Reviewer, is read-only in the mailbox itself: it may read, and may not
// send, delete or move mail out of a folder (Engine.MailboxReadOnly, enforced on
// webmail, IMAP, POP3 and SMTP submission). Account management is restricted to
// the VayuPress admin session whatever the role. Operators may also assign a
// custom (free-form) role string, which carries mailbox rights and no console.
const (
	RoleAdministrator = "administrator" // full console
	RoleEditor        = "editor"        // mail + editor console
	RoleAuthor        = "author"        // mail + author console
	RoleReviewer      = "reviewer"      // read-only mail: no send, no delete, no move
	// RoleMailbox is a mail-only identity: it can send and read its own
	// mailbox, but unlike administrator it grants NO access to the wider
	// VayuOS console — when such an account signs in through the membership
	// portal it is confined to the VayuMail surface (see resolveMailMember).
	RoleMailbox = "mailbox" // send + read own mailbox only; no console access
)

// BuiltinRoles is the set of first-class roles, in display order.
var BuiltinRoles = []string{RoleAdministrator, RoleEditor, RoleAuthor, RoleReviewer, RoleMailbox}

var builtinRoleSet = map[string]bool{
	RoleAdministrator: true, RoleEditor: true, RoleAuthor: true, RoleReviewer: true, RoleMailbox: true,
}

// IsBuiltinRole reports whether r is one of the first-class roles.
func IsBuiltinRole(r string) bool { return builtinRoleSet[strings.ToLower(strings.TrimSpace(r))] }

// normRole normalises a role string and falls back to the least-privilege
// mailbox role when empty/invalid, so an unspecified role never silently grants
// console access (security: console roles must be chosen deliberately).
func normRole(r string) string {
	r = strings.ToLower(strings.TrimSpace(r))
	if r == "" {
		return RoleMailbox
	}
	if builtinRoleSet[r] {
		return r
	}
	// Custom role: allow a conservative identifier charset only.
	for _, c := range r {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return RoleMailbox
		}
	}
	if len(r) > 32 {
		r = r[:32]
	}
	return r
}

// RoleReadOnly reports whether a role may only read its mailbox. An unknown or
// empty role is the mailbox role, which is not read-only.
func RoleReadOnly(role string) bool { return normRole(role) == RoleReviewer }

// Account is an admin-managed mailbox identity (email + password + role). It is
// independent of VayuPress CMS users so an operator can hand out mail-only
// addresses. Password hashing is done by the caller (the cmd layer, using the
// project's Argon2id helper); this store only persists the hash.
type Account struct {
	Email       string `json:"email"`
	FullName    string `json:"full_name"`
	Role        string `json:"role"`
	Active      bool   `json:"active"`
	TOTPEnabled bool   `json:"totp_enabled"`
	QuotaBytes  int64  `json:"quota_bytes"` // mailbox storage limit; 0 = unlimited
	Signature   string `json:"signature"`   // plain-text mail signature, appended on send
	ForwardTo   string `json:"forward_to"`  // auto-forward copies of inbound mail here; empty = off
	// RequireDeviceApproval: only approved device credentials sync mail over
	// IMAP/POP3/submission (ADR-0129). On by default.
	RequireDeviceApproval bool      `json:"require_device_approval"`
	CreatedAt             time.Time `json:"created_at"`
	// AvatarType is the MIME of the stored profile picture ("" = none). The image
	// bytes are fetched separately (Avatar) so listing stays light.
	AvatarType string `json:"avatar_type,omitempty"`
}

// maxSignatureBytes bounds a stored mail signature.
const maxSignatureBytes = 4096

// AccountStore persists mail accounts in SQLite.
type AccountStore struct {
	db *sql.DB
	// defaultDomain completes a bare local part into a full address so the same
	// mailbox asked for two ways resolves to one handover verdict.
	defaultDomain string
	handover      *handoverCache
	handoverOnce  sync.Once

	// totpCodec seals the totp_secret column at rest when installed
	// (UseTOTPCodec); nil keeps legacy plaintext behaviour for tests.
	totpCodec SecretCodec
}

// SecretCodec seals sensitive column values at rest. Satisfied by the
// service-credential store (internal/secrets) — audit: mailbox TOTP seeds sat
// as plaintext base32 in the database.
type SecretCodec interface {
	SealField(plaintext string) (string, error)
	OpenField(stored string) (string, error)
}

// UseTOTPCodec installs an at-rest codec for the totp_secret column. Legacy
// plaintext rows keep verifying (OpenField passes them through) and are
// re-sealed on their next write.
func (s *AccountStore) UseTOTPCodec(c SecretCodec) { s.totpCodec = c }

func (s *AccountStore) sealTOTP(secret string) (string, error) {
	if s.totpCodec == nil {
		return secret, nil
	}
	return s.totpCodec.SealField(secret)
}

func (s *AccountStore) openTOTP(stored string) string {
	if s.totpCodec == nil || stored == "" {
		return stored
	}
	pt, err := s.totpCodec.OpenField(stored)
	if err != nil {
		return "" // KEK changed under us: refuse rather than mislead (see users store)
	}
	return pt
}

// ErrHandedOverAccount is returned by the account mutations an operator may no
// longer perform on a mailbox that has been handed to its owner.
var ErrHandedOverAccount = errors.New("vayumail: this mailbox has been handed over; the operator cannot change its credentials")

// ErrTOTPEnabled is returned when enrolment is started for an account that
// already enforces TOTP. Replacing the factor requires turning the current one
// off with a valid code first; begin is for a new enrolment only.
var ErrTOTPEnabled = errors.New("vayumail: two-factor authentication is already enabled")

// SetDefaultDomain tells the store which domain a bare local part belongs to.
func (s *AccountStore) SetDefaultDomain(d string) { s.defaultDomain = d }

// NewAccountStore opens the store, creating its table if needed.
func NewAccountStore(db *sql.DB) (*AccountStore, error) {
	s := &AccountStore{db: db}
	if db == nil {
		return s, nil
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS vayumail_accounts(
		email TEXT PRIMARY KEY,
		password_hash TEXT NOT NULL,
		full_name TEXT NOT NULL DEFAULT '',
		active INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP);`); err != nil {
		return s, err
	}
	// Idempotent migration: add the role column for stores created before
	// v1.13.0. SQLite errors with "duplicate column name" if it already exists,
	// which we treat as success.
	if _, err := db.Exec(`ALTER TABLE vayumail_accounts ADD COLUMN role TEXT NOT NULL DEFAULT 'author'`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		return s, err
	}
	// Idempotent migration: optional TOTP 2FA for mailbox login. totp_secret
	// holds the base32 secret once enrolment begins; totp_enabled flips to 1
	// only after the operator verifies a code, so a half-finished enrolment can
	// never lock anyone out. Both default to "off" for existing accounts.
	for _, stmt := range []string{
		`ALTER TABLE vayumail_accounts ADD COLUMN totp_secret TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE vayumail_accounts ADD COLUMN totp_enabled INTEGER NOT NULL DEFAULT 0`,
		// Single-use TOTP (audit): records the last time step whose code was
		// consumed so a captured code cannot be replayed within its window.
		`ALTER TABLE vayumail_accounts ADD COLUMN totp_last_step INTEGER NOT NULL DEFAULT 0`,
		// Per-mailbox storage quota in bytes; 0 means unlimited. Existing accounts
		// default to unlimited so the migration changes no behaviour.
		`ALTER TABLE vayumail_accounts ADD COLUMN quota_bytes INTEGER NOT NULL DEFAULT 0`,
		// Per-account plain-text mail signature, appended on send. Empty for
		// existing accounts, so the migration changes no behaviour.
		`ALTER TABLE vayumail_accounts ADD COLUMN signature TEXT NOT NULL DEFAULT ''`,
		// Whether compose signs this account's messages (OpenPGP) unless the
		// message says otherwise.
		`ALTER TABLE vayumail_accounts ADD COLUMN sign_by_default INTEGER NOT NULL DEFAULT 0`,
		// Per-account auto-forward target: inbound mail is filed locally AND a
		// copy is relayed to this address. Empty (the default) means off.
		`ALTER TABLE vayumail_accounts ADD COLUMN forward_to TEXT NOT NULL DEFAULT ''`,
		// Vacation autoresponder (RFC 3834): enabled flag, subject/body, and an
		// optional active window (RFC3339 date-times; empty = unbounded side).
		`ALTER TABLE vayumail_accounts ADD COLUMN autoreply_enabled INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE vayumail_accounts ADD COLUMN autoreply_subject TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE vayumail_accounts ADD COLUMN autoreply_body TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE vayumail_accounts ADD COLUMN autoreply_from TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE vayumail_accounts ADD COLUMN autoreply_until TEXT NOT NULL DEFAULT ''`,
		// Device approval (ADR-0129): when 1 (the secure default), the raw mailbox
		// password no longer authenticates the mail protocols — only an APPROVED
		// device credential syncs mail. Bootstrapping (member login, device
		// registration) still accepts the password, so this can never lock the
		// holder out of registering a device.
		`ALTER TABLE vayumail_accounts ADD COLUMN require_device_approval INTEGER NOT NULL DEFAULT 1`,
		// Device approval is required of every mailbox: the operator made it
		// mandatory in November 2026, so the per-mailbox off switch is gone,
		// and a mailbox an earlier release let switch it off is switched on
		// at start. Its mail apps sync again once their device is approved;
		// app passwords keep working.
		`UPDATE vayumail_accounts SET require_device_approval = 1 WHERE require_device_approval <> 1`,
		// Retention (ADR-0130): read mail the holder hasn't deliberately saved
		// is permanently deleted this many days after it was read. 0 (the
		// default) disables the sweep, so the migration changes no behaviour.
		`ALTER TABLE vayumail_accounts ADD COLUMN retention_days INTEGER NOT NULL DEFAULT 0`,
		// Per-mailbox profile picture: the raw image bytes and its validated MIME.
		// avatar_type != '' signals presence without pulling the blob into List().
		// Empty for existing accounts, so the migration changes no behaviour.
		`ALTER TABLE vayumail_accounts ADD COLUMN avatar_blob BLOB`,
		`ALTER TABLE vayumail_accounts ADD COLUMN avatar_type TEXT NOT NULL DEFAULT ''`,
		// A sign-in name of the mailbox's own (signinname.go): when set, the
		// address no longer signs in. NULL for every existing account, so the
		// migration changes no behaviour.
		`ALTER TABLE vayumail_accounts ADD COLUMN signin_name TEXT`,
		// Model help (modelhelp.go): the holder's own switch, the operator's
		// leave to send to a provider outside the server, and how much was
		// sent where. Off, not allowed and nothing for every existing mailbox.
		`ALTER TABLE vayumail_accounts ADD COLUMN model_help INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE vayumail_accounts ADD COLUMN model_outside INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE vayumail_accounts ADD COLUMN model_sent INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE vayumail_accounts ADD COLUMN model_sent_to TEXT NOT NULL DEFAULT ''`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_vayumail_accounts_signin_name ON vayumail_accounts(signin_name) WHERE signin_name IS NOT NULL`,
	} {
		if _, err := db.Exec(stmt); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return s, err
		}
	}
	// Autoresponder dedupe log: one row per (mailbox, correspondent) recording
	// when we last auto-replied, so a sender gets at most one reply per window.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS vayumail_autoreply_log(
		mailbox TEXT NOT NULL,
		sender TEXT NOT NULL,
		sent_at DATETIME NOT NULL,
		PRIMARY KEY(mailbox, sender));`); err != nil {
		return s, err
	}
	// Per-mailbox address book. owner is the mailbox that saved the contact, so
	// each mailbox has its OWN private list — one mailbox's contacts are never
	// visible to another. PRIMARY KEY(owner,email) dedupes and makes saving an
	// upsert (re-saving a known address just refreshes the display name).
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS vayumail_contacts(
		owner TEXT NOT NULL,
		email TEXT NOT NULL,
		name TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY(owner, email));`); err != nil {
		return s, err
	}
	// Contact groups: a name on some of a mailbox's contacts
	// (contactgroups.go). The name compares without case, so Team and team
	// are one group.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS vayumail_contact_groups(
		owner TEXT NOT NULL,
		name TEXT NOT NULL COLLATE NOCASE,
		email TEXT NOT NULL,
		PRIMARY KEY(owner, name, email));`); err != nil {
		return s, err
	}
	// Cards and events as phones and desktop apps keep them in step (dav.go),
	// and which card holds which of the contacts' addresses. A UID names one
	// entry of a kind, as CardDAV and CalDAV require.
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS vayumail_dav(
		mailbox TEXT NOT NULL,
		kind TEXT NOT NULL,
		name TEXT NOT NULL,
		uid TEXT NOT NULL,
		etag TEXT NOT NULL,
		data BLOB NOT NULL,
		modified DATETIME NOT NULL,
		PRIMARY KEY(mailbox, kind, name),
		UNIQUE(mailbox, kind, uid));`,
		`CREATE TABLE IF NOT EXISTS vayumail_dav_emails(
		mailbox TEXT NOT NULL,
		name TEXT NOT NULL,
		email TEXT NOT NULL,
		PRIMARY KEY(mailbox, name, email));`,
		`CREATE INDEX IF NOT EXISTS vayumail_dav_emails_email ON vayumail_dav_emails(mailbox, email);`,
		// A mailbox's S/MIME certificate and chain, and its key sealed
		// (smime.go).
		`CREATE TABLE IF NOT EXISTS vayumail_smime(
		mailbox TEXT PRIMARY KEY,
		certs BLOB NOT NULL,
		key TEXT NOT NULL);`,
	} {
		if _, err := db.Exec(q); err != nil {
			return s, err
		}
	}
	// Alias addresses: extra receive-only addresses that deliver into an existing
	// mailbox (single-level: an alias always points at a real account, never at
	// another alias — enforced at creation).
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS vayumail_aliases(
		alias TEXT PRIMARY KEY,
		target TEXT NOT NULL,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP);`); err != nil {
		return s, err
	}
	// Throwaway addresses (throwaway.go): an alias a holder made for one
	// website, what it is for, how much mail it has taken, and whether it is
	// off. Every existing alias is kind '' and on, so nothing changes.
	for _, stmt := range []string{
		`ALTER TABLE vayumail_aliases ADD COLUMN kind TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE vayumail_aliases ADD COLUMN label TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE vayumail_aliases ADD COLUMN received INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE vayumail_aliases ADD COLUMN last_received DATETIME`,
		`ALTER TABLE vayumail_aliases ADD COLUMN off INTEGER NOT NULL DEFAULT 0`,
	} {
		if _, err := db.Exec(stmt); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return s, err
		}
	}
	return s, nil
}

// SetQuota sets an account's mailbox storage limit in bytes (0 = unlimited).
func (s *AccountStore) SetQuota(ctx context.Context, email string, bytes int64) error {
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	if bytes < 0 {
		bytes = 0
	}
	res, err := s.db.ExecContext(ctx, `UPDATE vayumail_accounts SET quota_bytes=? WHERE email=?`, bytes, normEmail(email))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("no such account")
	}
	return nil
}

// QuotaFor returns an account's storage limit in bytes (0 = unlimited / unknown).
func (s *AccountStore) QuotaFor(ctx context.Context, email string) int64 {
	if s.db == nil {
		return 0
	}
	var q int64
	_ = s.db.QueryRowContext(ctx, `SELECT quota_bytes FROM vayumail_accounts WHERE email=?`, normEmail(email)).Scan(&q)
	return q
}

func normEmail(e string) string { return strings.ToLower(strings.TrimSpace(e)) }

// SetSignature stores an account's plain-text mail signature (bounded). An empty
// string clears it.
func (s *AccountStore) SetSignature(ctx context.Context, email, sig string) error {
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	if len(sig) > maxSignatureBytes {
		sig = sig[:maxSignatureBytes]
	}
	res, err := s.db.ExecContext(ctx, `UPDATE vayumail_accounts SET signature=? WHERE email=?`, sig, normEmail(email))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("no such account")
	}
	return nil
}

// SetFullName changes an account's display name, the name on the mail it
// sends. It goes into a From header, so control characters (a line break
// would start a header of its own) are dropped, and it is bounded like the
// site's display names.
func (s *AccountStore) SetFullName(ctx context.Context, email, name string) error {
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name))
	if r := []rune(name); len(r) > maxFullNameRunes {
		name = string(r[:maxFullNameRunes])
	}
	res, err := s.db.ExecContext(ctx, `UPDATE vayumail_accounts SET full_name=? WHERE email=?`, name, normEmail(email))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("no such account")
	}
	return nil
}

// maxFullNameRunes bounds a display name: the site's display names stop at
// 120, and one person's name is one value in both places.
const maxFullNameRunes = 120

// SetSignByDefault sets whether compose signs the account's messages unless
// the message says otherwise.
func (s *AccountStore) SetSignByDefault(ctx context.Context, email string, on bool) error {
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	v := 0
	if on {
		v = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE vayumail_accounts SET sign_by_default=? WHERE email=?`, v, normEmail(email))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("no such account")
	}
	return nil
}

// SignsByDefault reports whether compose signs the account's messages.
func (s *AccountStore) SignsByDefault(ctx context.Context, email string) bool {
	if s.db == nil {
		return false
	}
	var v int
	_ = s.db.QueryRowContext(ctx, `SELECT sign_by_default FROM vayumail_accounts WHERE email=?`, normEmail(email)).Scan(&v)
	return v == 1
}

// SignatureFor returns an account's stored mail signature (empty when unset).
func (s *AccountStore) SignatureFor(ctx context.Context, email string) string {
	if s.db == nil {
		return ""
	}
	var sig string
	_ = s.db.QueryRowContext(ctx, `SELECT signature FROM vayumail_accounts WHERE email=?`, normEmail(email)).Scan(&sig)
	return sig
}

// Create adds a mail account. passwordHash must already be hashed by the caller.
func (s *AccountStore) Create(ctx context.Context, email, passwordHash, fullName, role string) error {
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	email = normEmail(email)
	if email == "" || !strings.Contains(email, "@") {
		return errors.New("invalid email address")
	}
	if passwordHash == "" {
		return errors.New("password required")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO vayumail_accounts(email,password_hash,full_name,role,active,created_at) VALUES(?,?,?,?,1,?)`,
		email, passwordHash, strings.TrimSpace(fullName), normRole(role), time.Now().UTC())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return errors.New("an account with that email already exists")
	}
	return err
}

// SetRole updates an account's role.
func (s *AccountStore) SetRole(ctx context.Context, email, role string) error {
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE vayumail_accounts SET role=? WHERE email=?`, normRole(role), normEmail(email))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("no such account")
	}
	return nil
}

// FullNameFor returns an account's display name, or "" when it has none (or
// there is no such account).
//
// It exists so the composer can put a friendly name in the From header without
// loading every mailbox on the install to find one — the same argument
// CountForDomain makes about counting. The send path and the draft autosave both
// call it, and the autosave runs on a timer while someone types.
func (s *AccountStore) FullNameFor(ctx context.Context, email string) string {
	if s.db == nil {
		return ""
	}
	var name string
	_ = s.db.QueryRowContext(ctx, `SELECT full_name FROM vayumail_accounts WHERE email=?`, normEmail(email)).Scan(&name)
	return strings.TrimSpace(name)
}

// RoleFor returns the role of an account, or "" if unknown.
func (s *AccountStore) RoleFor(ctx context.Context, email string) string {
	if s.db == nil {
		return ""
	}
	var role string
	_ = s.db.QueryRowContext(ctx, `SELECT role FROM vayumail_accounts WHERE email=?`, normEmail(email)).Scan(&role)
	return role
}

// SetPasswordHash updates the stored hash for an existing account.
func (s *AccountStore) SetPasswordHash(ctx context.Context, email, passwordHash string) error {
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	if passwordHash == "" {
		return errors.New("password required")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE vayumail_accounts SET password_hash=? WHERE email=?`, passwordHash, normEmail(email))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("no such account")
	}
	return nil
}

// SetActive enables or disables an account. A disabled account keeps its
// mailbox and password but cannot authenticate for SMTP/IMAP (HashFor returns
// "" for inactive accounts).
func (s *AccountStore) SetActive(ctx context.Context, email string, active bool) error {
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	v := 0
	if active {
		v = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE vayumail_accounts SET active=? WHERE email=?`, v, normEmail(email))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("no such account")
	}
	return nil
}

// perAddressTables lists the per-mailbox state Delete removes with the account,
// as (table, address column). Two of these hand out access and the rest are the
// departed holder's own data:
//
//	app_passwords      every enrolled device's credential — mail access itself
//	recovery_codes     a spent-nothing code resets the password on this address
//	recovery_tokens    the same, via an unexpired magic link
//	recovery_requests  a pending "operator, please help me back in" ticket
//	contacts           the holder's private address book
//	contact_groups     the groups in it
//	filters            rules that would run on somebody else's mail
//	rule_forwards      addresses that agreed to take the last holder's mail,
//	                   not the next one's
//	reminders_sent     which of the holder's reminders went out
//	booking_pages      the public pages that book into the holder's calendar,
//	bookings           and what was booked on them: a new holder of the
//	                   address did not offer them
//	drive, drive_versions  the holder's files (their bytes are set aside
//	                   with the mail, Engine.DeleteMailbox)
//	snooze             per-mailbox scheduling state
//	autoreply_log      auto-reply dedupe bookkeeping
//	scheduled          mail held to send later, which must not go out from a
//	                   mailbox that is gone
//	blocked            senders the mailbox refuses, which a new holder of the
//	                   address did not choose
//	templates          the holder's saved wording
//	contact_keys       the outside keys the holder chose to trust
//	saved_searches     the holder's kept searches
//	bounces            what the holder's sent mail did not reach
//	labels             the names on the holder's messages
//	dav, dav_emails    the cards and events the holder's apps keep in step
//	smime              the holder's S/MIME certificate and its sealed key
//
// vayumail_aliases is deliberately absent. An alias is operator configuration,
// visible and editable in the console, and silently deleting it on account
// removal would destroy a routing decision its owner never asked to lose.
var perAddressTables = [][2]string{
	{"vayumail_app_passwords", "email"},
	{"vayumail_recovery_codes", "email"},
	{"vayumail_recovery_tokens", "email"},
	{"vayumail_recovery_requests", "email"},
	{"vayumail_contacts", "owner"},
	{"vayumail_contact_groups", "owner"},
	{"vayumail_filters", "mailbox"},
	{"vayumail_rule_forwards", "mailbox"},
	{"vayumail_reminders_sent", "mailbox"},
	{"vayumail_booking_pages", "mailbox"},
	{"vayumail_bookings", "mailbox"},
	{"vayumail_drive", "mailbox"},
	{"vayumail_drive_versions", "mailbox"},
	{"vayumail_drive_shares", "mailbox"},
	// Shared with others, and shared with this address: an address issued
	// again does not inherit what was shared with the one before it.
	{"vayumail_drive_grants", "mailbox"},
	{"vayumail_drive_grants", "grantee"},
	// A connected tool, and the record of what it did, go with the mailbox.
	{"vayumail_connections", "mailbox"},
	{"vayumail_tool_calls", "mailbox"},
	{"vayumail_snooze", "mailbox"},
	{"vayumail_autoreply_log", "mailbox"},
	{"vayumail_scheduled", "owner"},
	{"vayumail_blocked", "mailbox"},
	{"vayumail_templates", "mailbox"},
	{"vayumail_contact_keys", "mailbox"},
	{"vayumail_saved_searches", "mailbox"},
	{"vayumail_bounces", "mailbox"},
	{"vayumail_labels", "mailbox"},
	{"vayumail_dav", "mailbox"},
	{"vayumail_dav_emails", "mailbox"},
	{"vayumail_smime", "mailbox"},
}

// Delete removes an account and the per-address state that outlived it.
//
// AUDIT FINDING (Section 2). This was a single-table DELETE, and every row keyed
// on the address stayed behind. Two of those grant access, so the account was
// gone while the way in was not: the departed holder's phone kept authenticating
// on its device credential, and an unspent recovery code or token still reset the
// password on that address. Reissuing the address — a role account changing hands
// — handed the new occupant's mailbox to whoever held it before.
//
// One transaction, because a half-deleted account is the dangerous state: an
// account row removed while its credentials survive is exactly the hole above,
// arrived at from the other direction.
//
// A missing table is not an error. Most of these are created lazily on first use
// by their own ensure* helper, so a store that never enrolled a device has no
// app-password table — and failing the delete over it would leave the operator
// unable to remove an account at all. Same tolerant re-run pattern as the
// duplicate-column migrations above.
func (s *AccountStore) Delete(ctx context.Context, email string) error {
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	addr := normEmail(email)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM vayumail_accounts WHERE email=?`, addr); err != nil {
		return err
	}
	for _, t := range perAddressTables {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+t[0]+` WHERE `+t[1]+`=?`, addr); err != nil &&
			!strings.Contains(err.Error(), "no such table") {
			return err
		}
	}
	return tx.Commit()
}

// HashFor returns the stored password hash for an account, or "" if unknown or
// inactive. The caller verifies it with the project's Argon2id helper.
func (s *AccountStore) HashFor(ctx context.Context, email string) string {
	if s.db == nil {
		return ""
	}
	var hash string
	_ = s.db.QueryRowContext(ctx, `SELECT password_hash FROM vayumail_accounts WHERE email=? AND active=1`, normEmail(email)).Scan(&hash)
	return hash
}

// List returns all accounts (no hashes).
func (s *AccountStore) List(ctx context.Context) ([]Account, error) {
	out := []Account{}
	if s.db == nil {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT email,full_name,role,active,totp_enabled,quota_bytes,signature,forward_to,require_device_approval,created_at,avatar_type FROM vayumail_accounts ORDER BY email`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a Account
		var active, totpEnabled, reqApproval int
		if err := rows.Scan(&a.Email, &a.FullName, &a.Role, &active, &totpEnabled, &a.QuotaBytes, &a.Signature, &a.ForwardTo, &reqApproval, &a.CreatedAt, &a.AvatarType); err != nil {
			return nil, err
		}
		a.Active = active == 1
		a.TOTPEnabled = totpEnabled == 1
		a.RequireDeviceApproval = reqApproval == 1
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountForDomain returns how many mailboxes exist on a host.
//
// It exists so a per-domain allowance can be enforced without listing every
// account on the install and filtering in Go: on a box carrying forty clients
// that is forty times the work on every mailbox creation, and it invites the
// caller to compare the wrong thing.
//
// The host is matched on the address's domain part, case-insensitively, against
// a bound parameter — never interpolated. An empty host counts nothing rather
// than everything, because "count the mailboxes on no domain" has no sensible
// answer and returning the whole install would make an allowance check pass or
// fail for reasons unrelated to the domain being checked.
func (s *AccountStore) CountForDomain(ctx context.Context, host string) (int, error) {
	host = strings.ToLower(strings.TrimSpace(host))
	if s.db == nil || host == "" {
		return 0, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM vayumail_accounts WHERE LOWER(SUBSTR(email, INSTR(email,'@')+1))=?`,
		host).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// SetAvatar stores a mailbox's profile picture (raw bytes + validated MIME). The
// caller enforces the size/type limits (see the cmd-layer upload handler).
func (s *AccountStore) SetAvatar(ctx context.Context, email string, blob []byte, mime string) error {
	if s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE vayumail_accounts SET avatar_blob=?, avatar_type=? WHERE email=?`,
		blob, mime, strings.ToLower(strings.TrimSpace(email)))
	return err
}

// ClearAvatar removes a mailbox's profile picture (the card falls back to initials).
func (s *AccountStore) ClearAvatar(ctx context.Context, email string) error {
	if s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE vayumail_accounts SET avatar_blob=NULL, avatar_type='' WHERE email=?`,
		strings.ToLower(strings.TrimSpace(email)))
	return err
}

// Avatar returns a mailbox's stored profile picture and its MIME, or (nil,"")
// when none is set.
func (s *AccountStore) Avatar(ctx context.Context, email string) ([]byte, string, error) {
	if s.db == nil {
		return nil, "", nil
	}
	var blob []byte
	var mime string
	err := s.db.QueryRowContext(ctx, `SELECT avatar_blob, avatar_type FROM vayumail_accounts WHERE email=?`,
		strings.ToLower(strings.TrimSpace(email))).Scan(&blob, &mime)
	if err == sql.ErrNoRows {
		return nil, "", nil
	}
	return blob, mime, err
}

// CountsByHost returns the number of mail accounts per domain host, keyed by the
// lowercased domain part of each account's address (the part after the last '@').
// It is a read-only reporting helper for the VayuDomains admin surface — the
// account model keys mailboxes by full email, so the host is derived rather than
// stored, and no delivery/auth path is involved (VayuDomains Stage 3a).
func (s *AccountStore) CountsByHost(ctx context.Context) (map[string]int, error) {
	out := map[string]int{}
	if s.db == nil {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT email FROM vayumail_accounts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var email string
		if err := rows.Scan(&email); err != nil {
			return nil, err
		}
		if i := strings.LastIndexByte(email, '@'); i >= 0 {
			out[strings.ToLower(email[i+1:])]++
		}
	}
	return out, rows.Err()
}

// RequireDeviceApproval reports whether device approval is enforced for a
// mailbox. An identity WITHOUT an account row (e.g. a CMS-only user) reports
// enforced too — the secure default — and its registered devices remain
// approvable from the console's Devices card, so there is always a path to a
// working credential. Only a nil store (no storage at all, hence no devices to
// approve) reports off.
// RetentionDays returns how many days after being READ a message may live
// before the retention sweep permanently deletes it (0 = retention off).
func (s *AccountStore) RetentionDays(ctx context.Context, email string) int {
	if s.db == nil {
		return 0
	}
	days := 0
	_ = s.db.QueryRowContext(ctx,
		`SELECT retention_days FROM vayumail_accounts WHERE email=?`, normEmail(email)).Scan(&days)
	if days < 0 {
		days = 0
	}
	return days
}

// SetRetentionDays stores the mailbox's auto-delete window (0 disables).
func (s *AccountStore) SetRetentionDays(ctx context.Context, email string, days int) error {
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	if days < 0 {
		days = 0
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE vayumail_accounts SET retention_days=? WHERE email=?`, days, normEmail(email))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("vayumail: no such account")
	}
	return nil
}

func (s *AccountStore) RequireDeviceApproval(ctx context.Context, email string) bool {
	if s.db == nil {
		return false
	}
	on := 1
	_ = s.db.QueryRowContext(ctx,
		`SELECT require_device_approval FROM vayumail_accounts WHERE email=?`, normEmail(email)).Scan(&on)
	return on == 1
}

// ── TOTP 2FA ─────────────────────────────────────────────────────────────────

// SetTOTPSecret stores a freshly generated (not-yet-verified) secret for an
// account and leaves 2FA disabled. EnableTOTP flips it on once a code is
// verified, so an abandoned enrolment never locks the holder out.
//
// It is an enrolment start, not an administrative reset: an enabled factor is
// never replaced or disabled here. Without that condition a hijacked member
// session could POST the member begin endpoint and swap the factor for its own
// authenticator without the current code that DisableTOTP demands.
//
// This is the operator path and refuses a handed-over mailbox. The member
// portal, having proved the caller holds the mailbox, uses
// SetTOTPSecretAsHolder: handover restricts the operator, not the holder.
func (s *AccountStore) SetTOTPSecret(ctx context.Context, email, secret string) error {
	return s.setTOTPSecret(ctx, email, secret, false)
}

// SetTOTPSecretAsHolder is SetTOTPSecret for the mailbox's own holder. The
// caller must already have authenticated the holder (the member portal
// resolves the signed-in member's own mailbox); handover does not block it.
func (s *AccountStore) SetTOTPSecretAsHolder(ctx context.Context, email, secret string) error {
	return s.setTOTPSecret(ctx, email, secret, true)
}

func (s *AccountStore) setTOTPSecret(ctx context.Context, email, secret string, asHolder bool) error {
	if !asHolder && s.IsHandedOver(email) {
		return ErrHandedOverAccount
	}
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	if strings.TrimSpace(secret) == "" {
		return errors.New("secret required")
	}
	stored, err := s.sealTOTP(secret)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE vayumail_accounts SET totp_secret=?, totp_enabled=0 WHERE email=? AND totp_enabled=0`, stored, normEmail(email))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		enabled, err := s.totpEnabledFor(ctx, email)
		if err != nil {
			return err
		}
		if enabled {
			return ErrTOTPEnabled
		}
		return errors.New("no such account")
	}
	return nil
}

// EnableTOTP marks 2FA active for an account whose enrolment is still pending.
// It is the operator path and refuses a handed-over mailbox.
func (s *AccountStore) EnableTOTP(ctx context.Context, email string) error {
	return s.enableTOTP(ctx, email, false)
}

// EnableTOTPAsHolder completes the holder's own pending enrolment. The caller
// must already have authenticated the holder; handover does not block it.
func (s *AccountStore) EnableTOTPAsHolder(ctx context.Context, email string) error {
	return s.enableTOTP(ctx, email, true)
}

func (s *AccountStore) enableTOTP(ctx context.Context, email string, asHolder bool) error {
	if !asHolder && s.IsHandedOver(email) {
		return ErrHandedOverAccount
	}
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE vayumail_accounts SET totp_enabled=1 WHERE email=? AND totp_secret<>'' AND totp_enabled=0`, normEmail(email))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		enabled, err := s.totpEnabledFor(ctx, email)
		if err != nil {
			return err
		}
		if enabled {
			return ErrTOTPEnabled
		}
		return errors.New("no enrolment in progress for this account")
	}
	return nil
}

// totpEnabledFor distinguishes the refusal causes after a conditional UPDATE
// matched no row. A missing account reads as disabled and keeps the caller's
// existing "no such account"/"no enrolment" error.
func (s *AccountStore) totpEnabledFor(ctx context.Context, email string) (bool, error) {
	var enabled int
	err := s.db.QueryRowContext(ctx,
		`SELECT totp_enabled FROM vayumail_accounts WHERE email=?`, normEmail(email)).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return enabled == 1, nil
}

// DisableTOTP turns 2FA off and clears the stored secret. This is the operator
// path; a handed-over mailbox refuses it because clearing the second factor is
// one of the moves that made "we cannot get into your account" false: the
// operator resets the password, clears the code, and signs in. Refusing it here
// as well as in the panel protects the other handlers and the CLI above the
// store.
func (s *AccountStore) DisableTOTP(ctx context.Context, email string) error {
	return s.disableTOTP(ctx, email, false)
}

// DisableTOTPAsHolder clears the holder's own second factor. The member portal
// calls it only after the session proves the holder and a current code is
// verified. Handover restricts the operator, not the holder.
func (s *AccountStore) DisableTOTPAsHolder(ctx context.Context, email string) error {
	return s.disableTOTP(ctx, email, true)
}

func (s *AccountStore) disableTOTP(ctx context.Context, email string, asHolder bool) error {
	if !asHolder && s.IsHandedOver(email) {
		return ErrHandedOverAccount
	}
	if s.db == nil {
		return errors.New("vayumail: no storage")
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE vayumail_accounts SET totp_secret='', totp_enabled=0 WHERE email=?`, normEmail(email))
	return err
}

// TOTPStatus returns the stored secret and whether 2FA is currently enforced
// for the account. An empty secret (or an unknown account) reports disabled.
func (s *AccountStore) TOTPStatus(ctx context.Context, email string) (secret string, enabled bool) {
	if s.db == nil {
		return "", false
	}
	var en int
	_ = s.db.QueryRowContext(ctx,
		`SELECT totp_secret, totp_enabled FROM vayumail_accounts WHERE email=?`, normEmail(email)).Scan(&secret, &en)
	return s.openTOTP(secret), en == 1
}

// ConsumeTOTPStep enforces single-use codes: it advances the account's last
// consumed time step only when step is strictly newer than what is recorded,
// reporting ok=false for a replay (audit: a captured mailbox code stayed valid
// for its whole ±30s window). Callers verify via totp.MatchAt first.
func (s *AccountStore) ConsumeTOTPStep(ctx context.Context, email string, step int64) (ok bool, err error) {
	if s.db == nil {
		return false, errors.New("vayumail: no storage")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE vayumail_accounts SET totp_last_step=? WHERE email=? AND totp_last_step<?`,
		step, normEmail(email), step)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}
