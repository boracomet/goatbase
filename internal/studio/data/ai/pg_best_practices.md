# Postgres Best Practices

## SQL Style Guidelines
- Ensure all generated SQL is valid for Postgres.
- Always escape single quotes within strings using double apostrophes (e.g., `'Night''s watch'`).
- Always quote identifiers (table names, column names) with double quotes when they contain uppercase letters (e.g., `SELECT "locationType" FROM "Locations"`), are PostgreSQL reserved words (e.g., `"order"`, `"select"`, `"table"`), or have special characters like dashes or spaces (e.g., `"user-name"`, `"created at"`). PostgreSQL normalizes unquoted identifiers to lowercase and reserves certain keywords.
- Terminate each SQL statement with a semicolon (
