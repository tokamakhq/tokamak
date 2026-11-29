# Database Design Guidelines

## Schema Naming
- Tables: plural snake_case (users, order_items, user_profiles)
- Columns: snake_case (created_at, user_id, is_active)
- Primary keys: id (auto-increment integer or UUID)
- Foreign keys: <singular_table>_id (user_id, order_id)
- Indexes: idx_<table>_<columns> (idx_users_email)
- Constraints: unique: uq_<table>_<column>, check: ck_<table>_<column>

## Required Columns
Every table should have:
- id (primary key)
- created_at (timestamp, default NOW())
- updated_at (timestamp, auto-updated on modification)
- For soft-delete tables: deleted_at (nullable timestamp)

## Migration Best Practices
- One migration file per logical change
- Migrations must be reversible (include up AND down)
- Never modify a migration that has run in production — create a new one
- Name format: YYYYMMDDHHMMSS_description.sql or sequential numbering
- Test migrations against a copy of production data, not just empty tables

## Indexing Strategy
- Index all foreign keys (join performance)
- Index columns used in WHERE clauses frequently
- Index columns used in ORDER BY
- Use partial indexes for filtered queries (WHERE deleted_at IS NULL)
- Composite indexes: put most selective column first
- Don't over-index — each index slows writes

## Relationship Modeling
- One-to-many: FK on the "many" side (orders.user_id -> users.id)
- Many-to-many: junction table (user_roles: user_id, role_id)
- One-to-one: FK with unique constraint, or embed in same table
- Self-referential: parent_id on same table (categories, comments)

## Common Pitfalls
- N+1 queries: use JOIN or eager loading, never query in a loop
- Missing indexes on FKs: causes slow JOINs
- Using TEXT for short strings: use VARCHAR with reasonable limits
- Storing money as float: use DECIMAL(19,4) or integer cents
- Storing timestamps without timezone: always use TIMESTAMPTZ
- Not using transactions for multi-table writes

## ORM Usage
- Use migrations, not auto-sync/auto-create for production schemas
- Prefer explicit queries over magic finders for complex logic
- Use query builder for dynamic filters, raw SQL for complex reports
- Always specify selected columns — avoid SELECT * in production code
