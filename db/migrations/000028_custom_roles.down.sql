-- Every custom role and grant is lost. Built-in roles are untouched. One statement for both tables:
-- the role_read_own policy on roles references role_grants.
DROP TABLE organization.role_grants, organization.roles;
ALTER TABLE organization.webhook_endpoints DROP CONSTRAINT uq_webhook_endpoints_organization_id_id;
