package organization

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/aasumitro/stratum/internal/platform/apperr"
)

func TestRoleWriteError(t *testing.T) {
	violation := func(constraint string) error {
		return fmt.Errorf("organization.insertGrant: %w", &pgconn.PgError{Code: "23503", ConstraintName: constraint})
	}
	cases := []struct {
		name string
		err  error
		code string
	}{
		{"an apperr passes through", apperr.Validation("ROLE_LIMIT_REACHED", "limit"), "ROLE_LIMIT_REACHED"},
		{"a missing role row", fmt.Errorf("organization.lockRole: %w", pgx.ErrNoRows), "ROLE_NOT_FOUND"},
		{"a taken name", violation("uq_roles_organization_id_name"), "ROLE_NAME_TAKEN"},
		{"the name check", violation("ck_roles_name"), "ROLE_NAME_RESERVED"},
		{"the capabilities check", violation("ck_roles_capabilities"), "INVALID_CAPABILITIES"},
		{"a role deleted meanwhile", violation("fk_role_grants_role"), "ROLE_NOT_FOUND"},
		{"no such member", violation("fk_role_grants_membership"), "MEMBER_NOT_FOUND"},
		{"no such endpoint", violation("fk_role_grants_webhook_endpoint"), "WEBHOOK_NOT_FOUND"},
		{"the same scope", violation("uq_role_grants_scope"), "GRANT_EXISTS"},
		{"a data exception", &pgconn.PgError{Code: "22001"}, "VALIDATION_FAILED"},
		{"anything else", errors.New("connection reset"), "ROLE_SAVE_FAILED"},
	}
	for _, tc := range cases {
		err := roleWriteError(tc.err, "ROLE_SAVE_FAILED", "failed to save the role")
		if appErr, ok := errors.AsType[*apperr.Error](err); !ok || appErr.Code != tc.code {
			t.Errorf("%s: want %s, got %v", tc.name, tc.code, err)
		}
	}
}

func TestCanonicalID(t *testing.T) {
	const id = "f81d4fae-7dec-11d0-a765-00a0c91e6bf6"
	for _, in := range []string{id, "urn:uuid:" + id, "{" + id + "}", "f81d4fae7dec11d0a76500a0c91e6bf6"} {
		if got, ok := canonicalID(in); !ok || got != id {
			t.Errorf("canonicalID(%q) = %q, %v; want %q", in, got, ok, id)
		}
	}
	for _, in := range []string{"", "not-a-uuid", id + "0"} {
		if _, ok := canonicalID(in); ok {
			t.Errorf("canonicalID(%q): want rejected", in)
		}
	}
}
