package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lib/pq"
)

// The generator READS the database to plan: the backend writes every link. The
// main connection is opened with default_transaction_read_only=on (lib/pq forwards
// unknown DSN keys as startup parameters) so a stray write fails instead of landing.
// The one exception is eligibility mode, which writes its two weekly tables through
// a separate connection opened by openWriteDB (see eligibility.go).

type userRow struct {
	UserID, VisibleID, Role string
	Disabled                bool
}

type asinRow struct {
	Status     string
	Visible    sql.NullBool
	AccessType string
}

type campaignPick struct {
	CampaignID   int
	GeoID        string
	Source       string // effective network key used for pacing
	Label        string // campaign.source as stored
	BrandID      int
	AdvertiserID string
}

type DB struct {
	db     *sql.DB
	prefix string
}

func openDB(cfg *Config) (*DB, error) { return openDBMode(cfg, true) }

// openWriteDB opens a writable connection. Only eligibility.go uses it, for the
// replace of the two eligibility tables.
func openWriteDB(cfg *Config) (*DB, error) { return openDBMode(cfg, false) }

func openDBMode(cfg *Config, readOnly bool) (*DB, error) {
	dsn := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=%s connect_timeout=15",
		quoteDSN(cfg.DBHost), quoteDSN(cfg.DBPort), quoteDSN(cfg.DBUser), quoteDSN(cfg.DBPass), quoteDSN(cfg.DBName), quoteDSN(cfg.DBSSLMode))
	if readOnly {
		dsn += " default_transaction_read_only=on"
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if err := withDBRetry(context.Background(), "connect", db.Ping); err != nil {
		db.Close()
		return nil, fmt.Errorf("db connect: %w", err)
	}
	return &DB{db: db, prefix: cfg.Prefix}, nil
}

// quoteDSN quotes a key/value DSN value so a password with spaces or quotes
// cannot break the connection string.
func quoteDSN(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `'`, `\'`)
	return "'" + v + "'"
}

func (d *DB) Close() { d.db.Close() }

func (d *DB) table(name string) string { return d.prefix + name }

// resolveTable mirrors vx-3-backend utils.GetTableName: the blue-green pointer
// {prefix}frontend_<base>.table_name, falling back to {prefix}<base>.
func (d *DB) resolveTable(ctx context.Context, base string) (string, error) {
	return d.resolvePointer(ctx, "frontend_"+base, d.table(base))
}

// resolvePointer reads {prefix}<pointer>.table_name. It falls back to fallback
// only when the pointer is absent: no pointer table, no row, or a blank name.
// Any other error (a dropped connection) is returned, so the caller can retry
// instead of silently reading the wrong blue-green half.
func (d *DB) resolvePointer(ctx context.Context, pointer, fallback string) (string, error) {
	var name string
	err := d.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT table_name FROM %s LIMIT 1`, d.table(pointer))).Scan(&name)
	switch {
	case err == nil:
	case errors.Is(err, sql.ErrNoRows), isUndefinedTable(err):
		name = ""
	default:
		return "", fmt.Errorf("read %s: %w", d.table(pointer), err)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = fallback
	}
	if !identRe.MatchString(name) {
		return "", fmt.Errorf("refusing table name %q from %s", name, d.table(pointer))
	}
	return name, nil
}

// isUndefinedTable reports PostgreSQL 42P01 (relation does not exist).
func isUndefinedTable(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "42P01"
}

func (d *DB) users(ctx context.Context, visibleIDs []string) (map[string]userRow, error) {
	rows, err := d.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT user_id, visible_id, COALESCE(role, ''), COALESCE(status, '')
		FROM %s WHERE visible_id = ANY($1)`, d.table("user")), pq.Array(visibleIDs))
	if err != nil {
		return nil, fmt.Errorf("read users: %w", err)
	}
	defer rows.Close()
	out := map[string]userRow{}
	for rows.Next() {
		var u userRow
		var status string
		if err := rows.Scan(&u.UserID, &u.VisibleID, &u.Role, &status); err != nil {
			return nil, err
		}
		u.Disabled = strings.EqualFold(strings.TrimSpace(status), "disabled")
		if prev, ok := out[u.VisibleID]; ok {
			// Same rule as the backend's storedStatusIsDisabled: any disabled row wins.
			u.Disabled = u.Disabled || prev.Disabled
		}
		out[u.VisibleID] = u
	}
	return out, rows.Err()
}

func (d *DB) asins(ctx context.Context, asinTable string, asins []string) (map[string]asinRow, error) {
	rows, err := d.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT asin, COALESCE(asin_status, ''), asin_visibility,
		       COALESCE(NULLIF(asin_access_type, ''), 'public')
		FROM %s WHERE asin = ANY($1)`, asinTable), pq.Array(asins))
	if err != nil {
		return nil, fmt.Errorf("read asins: %w", err)
	}
	defer rows.Close()
	out := map[string]asinRow{}
	for rows.Next() {
		var a string
		var r asinRow
		if err := rows.Scan(&a, &r.Status, &r.Visible, &r.AccessType); err != nil {
			return nil, err
		}
		out[a] = r
	}
	return out, rows.Err()
}

// privateGrants returns "asin|user_id" for every private-ASIN grant among the inputs.
func (d *DB) privateGrants(ctx context.Context, asins, userIDs []string) (map[string]bool, error) {
	rows, err := d.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT asin, user_id FROM %s
		WHERE asin = ANY($1) AND user_id = ANY($2)`, d.table("asin_private_access")),
		pq.Array(asins), pq.Array(userIDs))
	if err != nil {
		return nil, fmt.Errorf("read private grants: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var a, u string
		if err := rows.Scan(&a, &u); err != nil {
			return nil, err
		}
		out[a+"|"+u] = true
	}
	return out, rows.Err()
}

// pickCampaigns mirrors the bulk-link auto-resolve (vx-3-backend bulk_link.go):
// each ASIN's most recently associated active campaign, restricted to geoID.
func (d *DB) pickCampaigns(ctx context.Context, cpTable, campTable string, asins []string, geoID string) (map[string]campaignPick, error) {
	rows, err := d.db.QueryContext(ctx, fmt.Sprintf(`
		WITH ranked AS (
			SELECT cp.asin, cp.campaign_id, c.geo_id, COALESCE(c.source, '') AS source,
			       COALESCE(c.brand_id, 0) AS brand_id, COALESCE(c.advertiser_id, '') AS advertiser_id,
			       ROW_NUMBER() OVER (
			           PARTITION BY cp.asin
			           ORDER BY cp.created_at DESC NULLS LAST, cp.campaign_id DESC
			       ) AS rn
			FROM %s cp
			JOIN %s c ON c.campaign_id = cp.campaign_id
			WHERE cp.asin = ANY($1)
			  AND cp.is_active = true
			  AND c.is_active = true AND c.is_deleted = false AND c.status = 'active'
			  AND UPPER(c.geo_id) = $2
		)
		SELECT asin, campaign_id, geo_id, source, brand_id, advertiser_id FROM ranked WHERE rn = 1`,
		cpTable, campTable), pq.Array(asins), geoID)
	if err != nil {
		return nil, fmt.Errorf("resolve campaigns: %w", err)
	}
	defer rows.Close()
	out := map[string]campaignPick{}
	for rows.Next() {
		var a string
		var p campaignPick
		if err := rows.Scan(&a, &p.CampaignID, &p.GeoID, &p.Label, &p.BrandID, &p.AdvertiserID); err != nil {
			return nil, err
		}
		out[a] = p
	}
	return out, rows.Err()
}

// chainSource mirrors resolveCampaignChainSource: brand -> advertiser -> source.
// ok=false when the chain resolves nothing.
func (d *DB) chainSource(ctx context.Context, brandTable string, brandID int, advertiserID string) (string, bool) {
	var name string
	err := d.db.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT COALESCE(src.source_name, '')
		FROM %s adv
		JOIN %s src ON src.source_id = adv.source_id
		WHERE adv.advertiser_id = COALESCE(
		    (SELECT NULLIF(b.advertiser_id, '') FROM %s b WHERE b.brand_id = $1 LIMIT 1),
		    NULLIF($2, ''))
		LIMIT 1`, d.table("advertiser"), d.table("source"), brandTable),
		brandID, advertiserID).Scan(&name)
	if err != nil {
		return "", false
	}
	return name, true
}

// existingLinkNames returns, per "affiliate|asin", the link_names already stored
// for the configured sub_id.
func (d *DB) existingLinkNames(ctx context.Context, affiliates, asins []string, subID string) (map[string][]string, error) {
	rows, err := d.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT affiliate_id, asin, COALESCE(link_name, '')
		FROM %s
		WHERE affiliate_id = ANY($1) AND asin = ANY($2) AND COALESCE(sub_id, '') = $3`, d.table("link")),
		pq.Array(affiliates), pq.Array(asins), subID)
	if err != nil {
		return nil, fmt.Errorf("read existing links: %w", err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var aff, asin, name string
		if err := rows.Scan(&aff, &asin, &name); err != nil {
			return nil, err
		}
		out[aff+"|"+asin] = append(out[aff+"|"+asin], name)
	}
	return out, rows.Err()
}

// storedLinkType reads the link_type of the newest link matching a name the
// generator just created ("<AFF>_API_<name>" as the backend stores it).
func (d *DB) storedLinkType(ctx context.Context, affiliate, asin, name string) (string, error) {
	var lt string
	err := d.db.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT COALESCE(link_type, '') FROM %s
		WHERE affiliate_id = $1 AND asin = $2 AND link_name IN ($3, $4)
		ORDER BY created_at DESC NULLS LAST LIMIT 1`, d.table("link")),
		affiliate, asin, affiliate+"_API_"+name, name).Scan(&lt)
	return lt, err
}
