# PostgreSQL RLS in Supabase: Condensed Guide

## What is RLS?
Row-Level Security (RLS) restricts which table rows are visible or modifiable by users, defined through security policies. In Supabase, enabling RLS applies these filters automatically—no app code changes are needed. When combined with Supabase Auth, relevant `WHERE` clauses are injected based on the user's identity or JWT claims.

## Core Concepts
- **Enable RLS:** By default, Supabase Dashboard tables have RLS enabled. For SQL-created tables, use:
  ```sql
  ALTER TABLE table_name ENABLE ROW LEVEL SECURITY;
  ```
- **Default Behavior:** Once enabled, all access is denied (except for the owner or superuser) until appropriate policies are defined.
- **Secure by Default:** Depending on the user's [Data API settings](https://supabase.com/dashboard/project/<ref>/integrations/data_api/settings), newly created tables may not be automatically exposed via the Data API. If this is the case, `anon` and `authenticated` roles will need to be explicitly granted access. Note that RLS controls which *rows* are visible once a table is accessible, not whether the table is accessible at all. When a user reports a SQL-created table is unexpectedly inaccessible, check their Data API settings and whether the roles have been granted access via explicit `GRANT` SQL. When granting public (`anon`/`authenticated`) access, always recommend enabling RLS too. See the "Exposing a Table to the Data API" section below for the full setup workflow.

### Policy Types
- **SELECT:** Use `USING` to filter visible rows on read.
- **INSERT:** Use `WITH CHECK` to limit which rows can be inserted.
- **UPDATE:** Use `USING` to determine which existing rows are updatable, and `WITH CHECK` to restrict changes.
- **DELETE:** Use `USING` to control which rows can be deleted.
- Policies may also apply to **ALL** operations.

### Policy Syntax
```sql
CREATE POLICY name ON table
  [FOR { ALL | SELECT | INSERT | UPDATE | DELETE }]
  [TO { role | PUBLIC | CURRENT_USER }]
  [USING (expression)]
  [WITH CHECK (expression)];
```

## Supabase Auth Functions
- `auth.uid()`: Returns the current user's UUID (for direct user access control).
- `auth.jwt()`: Retrieves the full JWT token (use to access custom claims, e.g., tenant or role).

## Supabase Built-In Roles
- `anon`: Public/unauthenticated users.
- `authenticated`: Logged-in users.
- `service_role`: Full access, bypasses RLS.

## RLS Patterns in Supabase
### User Ownership (Single-Tenant)
```sql
-- Users access only their own data
grant select, insert, update, delete on user_documents to authenticated;
CREATE POLICY "User view" ON user_documents FOR SELECT TO authenticated USING ((SELECT auth.uid()) = user_id);
CREATE POLICY "User insert" ON user_documents FOR INSERT TO authenticated WITH CHECK ((SELECT auth.uid()) = user_id);
CREATE POLICY "User update" ON user_documents FOR UPDATE TO authenticated USING ((SELECT auth.uid()) = user_id) WITH CHECK ((SELECT auth.uid()) = user_id);
CREATE POLICY "User delete" ON user_documents FOR DELETE TO authenticated USING ((SELECT auth.uid()) = user_id);
```

### Multi-Tenant & Organization Isolation
```sql
-- Restrict based on tenant from JWT claim
CREATE POLICY "Tenant access" ON customers FOR SELECT TO authenticated USING (tenant_id = (auth.jwt() ->> 'tenant_id')::uuid);
-- Restrict based on organization via join
grant select on projects to authenticated;
CREATE POLICY "Org member access" ON projects FOR SELECT TO authenticated USING (organization_id IN (
  SELECT organization_id FROM user_organizations WHERE user_id = (SELECT auth.uid())
));
```

### Role-Based Access
```sql
-- Custom roles from JWT
CREATE POLICY "Admin view" ON sensitive_data FOR SELECT TO authenticated USING ((auth.jwt() ->> 'user_role') = 'admin');
-- Multi-role support
CREATE POLICY "Multi-role access" ON documents FOR SELECT TO authenticated USING ((auth.jwt() ->> 'user_role') = ANY(ARRAY['admin','editor','viewer']));
```

### Conditional/Time-Based Access
```sql
-- Allow access only for users with an active subscription
CREATE POLICY "Active subscribers" ON premium_content FOR SELECT TO authenticated USING (
  (SELECT auth.uid()) IS NOT NULL AND EXISTS (
    SELECT 1 FROM subscriptions WHERE user_id = (SELECT auth.uid()) AND status = 'active' AND expires_at > NOW()
  )
);
```

## Advanced Patterns: Security Definer & Custom Claims
- Use `SECURITY DEFINER` helper functions for complex JOIN checks (e.g., returning tenant_id for the user).
- Always revoke `EXECUTE` on helper functions from `anon` and `authenticated` roles.
- Implement flexible RBAC using custom DB tables/functions via JWT claims or cross-table relationships.

## Best Practices
1. **Enable RLS for all public/user tables.**
2. **Wrap `auth.uid()` with `SELECT` for better execution plan caching:**
   ```sql
   CREATE POLICY ... USING ((SELECT auth.uid()) = user_id);
   ```
3. **Index columns** (e.g., user_id, tenant_id) referenced in policy conditions.
4. **Prefer `IN`/`ANY` over JOIN:** Subqueries in `USING`/`WITH CHECK` clauses typically scale better than full JOINs.
5. **Explicitly specify roles in `TO` to limit policy scope.**
6. **Test as multiple users and measure performance with RLS enabled.**
7. **Avoid broad public predicates for user data:** Do not expose user/profile rows with a `SELECT` policy like `USING (is_approved = true)` unless the user explicitly confirms those rows are intentionally public. Prefer ownership, relationship, organization, role, or authenticated-viewer constraints.

## Pitfalls
- `auth.uid()` returns NULL if the JWT or request context is missing.
- Always specify the `TO` clause for clarity and safety.
- Each policy applies to a single operation (only one per `FOR` clause).
- `CREATE POLICY IF NOT EXISTS` is not supported.
- Functions declared as `SECURITY DEFINER` should not be executable by public roles.

## Minimal Working Example: Multi-Tenant
```sql
-- Enable RLS
ALTER TABLE customers ENABLE ROW LEVEL SECURITY;

-- Secure helper function
CREATE OR REPLACE FUNCTION get_user_tenant() RETURNS uuid LANGUAGE sql SECURITY DEFINER STABLE AS $$
  SELECT tenant_id FROM user_profiles WHERE auth_user_id = auth.uid();
$$;
REVOKE EXECUTE ON FUNCTION get_user_tenant() FROM anon, authenticated;

-- Policies
CREATE POLICY "Tenant read" ON customers FOR SELECT TO authenticated USING (tenant_id = get_user_tenant());
CREATE POLICY "Tenant write" ON customers FOR INSERT TO authenticated WITH CHECK (tenant_id = get_user_tenant());

-- Helpful index
CREATE INDEX idx_customers_tenant ON customers(tenant_id);
```

## Exposing a Table to the Data API
After creating a table that needs to be accessible via the Data API (PostgREST), follow these steps:

**Step 1 — Check existing privileges**
```sql
SELECT grantee, privilege_type
FROM information_schema.role_table_grants
WHERE table_schema = 'public'
  AND table_name = 'your_table'
  AND grantee IN ('anon', 'authenticated', 'service_role');
```
If the result is empty, the table has no API access. Proceed to step 2.

**Step 2 — Grant role privileges**
```sql
-- anon: read-only public access
GRANT SELECT ON public.your_table TO anon;
-- authenticated: full CRUD (RLS policies will restrict which rows)
GRANT SELECT, INSERT, UPDATE, DELETE ON public.your_table TO authenticated;
-- service_role: full access, bypasses RLS
GRANT ALL ON public.your_table TO service_role;
```
Only grant the roles the table actually needs (e.g. omit `anon` for user-private tables).

**Step 3 — Enable RLS**
Tables must never be publicly exposed without row-level access control.
```sql
ALTER TABLE public.your_table ENABLE ROW LEVEL SECURITY;
```

**Step 4 — Write RLS policies**
Define policies appropriate to the table's access model (see RLS Policies section above).

**Error recovery:** If a query fails with a permission error, read the `hint` field in the error response — it will indicate missing grants and allow you to self-correct.

## Complex RLS
To learn more about advanced RLS patterns, use the `search_docs` tool to search the Supabase documentation for relevant topics. Before each use of the tool, state the intended query and desired outcome in one sentence. After each external search or code change, validate results in 1-2 lines and decide on the next step or propose a correction if necessary.
