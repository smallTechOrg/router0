package orgs

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrIdentityConflict: the email is already linked to a different Zer0 identity.
	ErrIdentityConflict = errors.New("email linked to another zer0 identity")
	// ErrOrgNotFound: the configured org for the tenant (ROUTER0_ZER0_TENANT_ORGS) does not
	// exist, or already belongs to another tenant.
	ErrOrgNotFound = errors.New("mapped org not found")
)

// Zer0Identity is a verified Zer0 sign-in, already mapped to router0 terms.
type Zer0Identity struct {
	Tenant, Sub, Email string
	// SeedOrgID is the org ROUTER0_ZER0_TENANT_ORGS names for the tenant ("" if none). It is
	// used only while no org belongs to the tenant yet: that org is then linked to it.
	SeedOrgID string
	OrgRole   string // owner, admin or member (from the Zer0 role)
}

// Zer0User is the router0 user a Zer0 sign-in resolved to.
type Zer0User struct {
	ID, Email, Role, Status string // Role = platform role (user|admin)
	Org                     Org
	Created                 bool
	OrgCreated              bool   // the tenant's org was created by this sign-in
	MovedFrom               string // org the user was a member of before (moved to the tenant's org)
}

// TenantOrg returns the org that belongs to a Zer0 tenant, in tx:
//
//   - the org linked to the tenant (orgs.zer0_tenant);
//   - else seedOrgID (from ROUTER0_ZER0_TENANT_ORGS), now linked to the tenant
//     (ErrOrgNotFound if it does not exist or belongs to another tenant);
//   - else a new org named after the tenant, linked to it (created = true).
func TenantOrg(ctx context.Context, tx pgx.Tx, tenant, seedOrgID string) (org Org, created bool, err error) {
	find := func() error {
		return tx.QueryRow(ctx, `SELECT id::text, name FROM orgs WHERE zer0_tenant = $1`, tenant).Scan(&org.ID, &org.Name)
	}
	if err = find(); !errors.Is(err, pgx.ErrNoRows) {
		return org, false, err
	}
	if seedOrgID != "" {
		err = tx.QueryRow(ctx,
			`UPDATE orgs SET zer0_tenant = $2, updated_at = NOW() WHERE id = $1 AND zer0_tenant IS NULL RETURNING id::text, name`,
			seedOrgID, tenant).Scan(&org.ID, &org.Name)
		if errors.Is(err, pgx.ErrNoRows) {
			return Org{}, false, ErrOrgNotFound
		}
		return org, false, err
	}
	// ON CONFLICT: a concurrent first sign-in of the same tenant created it; use theirs.
	err = tx.QueryRow(ctx,
		`INSERT INTO orgs (name, zer0_tenant) VALUES ($1, $1)
		 ON CONFLICT (zer0_tenant) WHERE zer0_tenant IS NOT NULL DO NOTHING
		 RETURNING id::text, name`, tenant).Scan(&org.ID, &org.Name)
	if errors.Is(err, pgx.ErrNoRows) {
		return org, false, find()
	}
	return org, err == nil, err
}

// ProvisionZer0User finds or creates the router0 user for a verified Zer0 sign-in
// and puts it in its tenant's org with the role Zer0 gives it, in one transaction:
//
//   - the org is the tenant's (TenantOrg: linked, else the seed org, else created);
//   - find the user by (tenant, sub); else by email (and link it); else create;
//   - a disabled user gets ErrUserDisabled;
//   - membership: the user is a member of the tenant's org only (a membership in another
//     org, e.g. a personal org from before Zer0 sign-in, is moved), and the org role is
//     always id.OrgRole: Zer0 decides it on every sign-in.
func ProvisionZer0User(ctx context.Context, pool *pgxpool.Pool, id Zer0Identity) (Zer0User, error) {
	email := strings.ToLower(strings.TrimSpace(id.Email))
	var u Zer0User
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		u = Zer0User{}
		org, orgCreated, err := TenantOrg(ctx, tx, id.Tenant, id.SeedOrgID)
		if err != nil {
			return err
		}
		u.OrgCreated = orgCreated

		err = tx.QueryRow(ctx,
			`SELECT id::text, email, role, status FROM users WHERE zer0_tenant = $1 AND zer0_sub = $2 FOR UPDATE`,
			id.Tenant, id.Sub).Scan(&u.ID, &u.Email, &u.Role, &u.Status)
		switch {
		case err == nil:
			if u.Email != email {
				if _, err := tx.Exec(ctx, `UPDATE users SET email = $2, updated_at = NOW() WHERE id = $1`, u.ID, email); err != nil {
					if isUnique(err) {
						return ErrIdentityConflict
					}
					return err
				}
				u.Email = email
			}
		case errors.Is(err, pgx.ErrNoRows):
			var linkedSub *string
			err = tx.QueryRow(ctx,
				`SELECT id::text, email, role, status, zer0_sub FROM users WHERE email = $1 FOR UPDATE`,
				email).Scan(&u.ID, &u.Email, &u.Role, &u.Status, &linkedSub)
			switch {
			case err == nil:
				if linkedSub != nil {
					return ErrIdentityConflict
				}
				if _, err := tx.Exec(ctx, `UPDATE users SET zer0_tenant = $2, zer0_sub = $3, updated_at = NOW() WHERE id = $1`,
					u.ID, id.Tenant, id.Sub); err != nil {
					return err
				}
			case errors.Is(err, pgx.ErrNoRows):
				err = tx.QueryRow(ctx,
					`INSERT INTO users (email, role, status, zer0_tenant, zer0_sub)
					 VALUES ($1, 'user', 'active', $2, $3)
					 RETURNING id::text, email, role, status`,
					email, id.Tenant, id.Sub).Scan(&u.ID, &u.Email, &u.Role, &u.Status)
				if err != nil {
					if isUnique(err) {
						return ErrIdentityConflict
					}
					return err
				}
				u.Created = true
			default:
				return err
			}
		default:
			return err
		}
		if u.Status == "disabled" {
			return ErrUserDisabled
		}

		var curOrg, curRole string
		err = tx.QueryRow(ctx, `SELECT org_id::text, role FROM org_members WHERE user_id = $1 FOR UPDATE`, u.ID).Scan(&curOrg, &curRole)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if err := AddMember(ctx, tx, org.ID, u.ID, id.OrgRole); err != nil {
				return err
			}
		case err != nil:
			return err
		case !strings.EqualFold(curOrg, org.ID):
			// A member of another org (e.g. their personal org from before Zer0 sign-in) moves to the
			// tenant's org. That org and its tokens and keys stay as they are.
			if _, err := tx.Exec(ctx, `UPDATE org_members SET org_id = $2, role = $3, created_at = NOW() WHERE user_id = $1`,
				u.ID, org.ID, id.OrgRole); err != nil {
				return err
			}
			u.MovedFrom = curOrg
		case curRole != id.OrgRole:
			if _, err := tx.Exec(ctx, `UPDATE org_members SET role = $3 WHERE org_id = $1 AND user_id = $2`, org.ID, u.ID, id.OrgRole); err != nil {
				return err
			}
		}
		u.Org = Org{ID: org.ID, Name: org.Name, Role: id.OrgRole}
		return nil
	})
	if err != nil {
		return Zer0User{}, err
	}
	return u, nil
}

func isUnique(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
