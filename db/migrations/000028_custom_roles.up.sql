-- Custom roles: an organization's owner defines roles from the grantable capabilities and grants
-- them to members, on the whole organization or on one webhook endpoint. The built-in role stays in
-- memberships.role; a grant only adds to it. No grant exists after this migration, so every
-- membership keeps exactly the access it had.

-- A grant names its webhook endpoint together with the organization, so a grant can never point at
-- another organization's endpoint. This key exists for that composite foreign key.
ALTER TABLE organization.webhook_endpoints
    ADD CONSTRAINT uq_webhook_endpoints_organization_id_id UNIQUE (organization_id, id);

CREATE TABLE organization.roles (
    id              UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id UUID        NOT NULL,
    name            TEXT        NOT NULL,
    capabilities    TEXT[]      NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_roles_organization FOREIGN KEY (organization_id)
        REFERENCES organization.organizations (id) ON DELETE CASCADE,
    CONSTRAINT uq_roles_organization_id_id UNIQUE (organization_id, id),
    CONSTRAINT ck_roles_name CHECK (name = btrim(name) AND char_length(name) BETWEEN 1 AND 50
                                    AND lower(name) NOT IN ('owner', 'admin', 'member')),
    -- The grantable set. A capability outside it (an owner-only power) can never sit in a custom
    -- role, whatever writes the row. Making another capability grantable is a migration on purpose.
    CONSTRAINT ck_roles_capabilities CHECK (
        cardinality(capabilities) > 0
        AND capabilities <@ ARRAY['auditLog.view', 'billing.view', 'webhooks.view', 'webhooks.manage']
        AND (NOT capabilities @> ARRAY['webhooks.manage'] OR capabilities @> ARRAY['webhooks.view']))
);
CREATE UNIQUE INDEX uq_roles_organization_id_name ON organization.roles (organization_id, lower(name));

-- webhook_endpoint_id NULL is the whole organization. Every foreign key cascades. Never SET NULL:
-- it would turn a one-endpoint grant into an organization-wide one.
CREATE TABLE organization.role_grants (
    id                  UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id     UUID        NOT NULL,
    role_id             UUID        NOT NULL,
    auth_sub            TEXT        NOT NULL,
    webhook_endpoint_id UUID,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fk_role_grants_role FOREIGN KEY (organization_id, role_id)
        REFERENCES organization.roles (organization_id, id) ON DELETE CASCADE,
    CONSTRAINT fk_role_grants_membership FOREIGN KEY (organization_id, auth_sub)
        REFERENCES organization.memberships (organization_id, auth_sub) ON DELETE CASCADE,
    CONSTRAINT fk_role_grants_webhook_endpoint FOREIGN KEY (organization_id, webhook_endpoint_id)
        REFERENCES organization.webhook_endpoints (organization_id, id) ON DELETE CASCADE,
    CONSTRAINT uq_role_grants_scope
        UNIQUE NULLS NOT DISTINCT (organization_id, auth_sub, role_id, webhook_endpoint_id)
);
CREATE INDEX idx_role_grants_role_id ON organization.role_grants (organization_id, role_id);
CREATE INDEX idx_role_grants_webhook_endpoint_id ON organization.role_grants (organization_id, webhook_endpoint_id)
    WHERE webhook_endpoint_id IS NOT NULL;

ALTER TABLE organization.roles       ENABLE ROW LEVEL SECURITY;
ALTER TABLE organization.roles       FORCE ROW LEVEL SECURITY;
ALTER TABLE organization.role_grants ENABLE ROW LEVEL SECURITY;
ALTER TABLE organization.role_grants FORCE ROW LEVEL SECURITY;

CREATE POLICY role_isolation ON organization.roles
    USING (organization_id = NULLIF(current_setting('app.organization_id', true), '')::uuid)
    WITH CHECK (organization_id = NULLIF(current_setting('app.organization_id', true), '')::uuid);
-- A member reads the roles granted to them in every organization: the data export runs with only
-- app.auth_sub set. Reads only; every write stays scoped to one organization.
CREATE POLICY role_read_own ON organization.roles FOR SELECT
    USING (EXISTS (SELECT 1 FROM organization.role_grants g
                   WHERE g.organization_id = roles.organization_id AND g.role_id = roles.id
                     AND g.auth_sub = current_setting('app.auth_sub', true)));

CREATE POLICY role_grant_isolation ON organization.role_grants
    USING (organization_id = NULLIF(current_setting('app.organization_id', true), '')::uuid)
    WITH CHECK (organization_id = NULLIF(current_setting('app.organization_id', true), '')::uuid);
-- Never references roles: role_read_own references role_grants, and a policy cycle would recurse.
CREATE POLICY role_grant_read_own ON organization.role_grants FOR SELECT
    USING (auth_sub = current_setting('app.auth_sub', true));

-- The runtime roles get both tables through the default privileges. Operator logins bypass RLS and
-- only read these tables.
GRANT SELECT ON organization.roles, organization.role_grants TO stratum_operator;
