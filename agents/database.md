# Database

The SQLite store under `src/database` and the test that holds its schema.

## Database standards

`TestDatabaseStandards` in `src/database` asks the schema AutoMigrate actually
produces, rather than the struct tags that ask for it: snake_case tables and
columns, a `created_at`, and an index on every column a query filters or orders
by. A `gorm:"column:..."` tag naming something else satisfies the struct and
fails the test, which is the point.

There are no migration files here and no information_schema to query, so these
questions go through `sqlite_schema` and the pragmas.

Nothing carries `updated_at`, because a capture is written once and never
edited, so the test does not ask for one.

## Queries

Select only consumed columns. Use existence/count queries for predicates and
batch related lookups rather than reading one row per item.

## Captured data is ephemeral

SQLite defaults to the container's writable layer. `DATABASE_PATH` can select
a file on an ephemeral writable mount for a read-only root filesystem. Capture
history is lost when that storage is replaced. That is a product decision,
recorded in PRODUCT.md under Technical constraints and Product Principles:
there is no durable store and no migration path.
