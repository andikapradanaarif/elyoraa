#!/bin/sh
set -e

# config.Load reads ENV_FILE/.env with godotenv. Do not source it here: .env
# values are data, not shell code.
exec /app/elyoraa
