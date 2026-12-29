#!/bin/sh
# Starts throwaway containers for TestSpecs: one PostgreSQL with two copies of
# the PostgREST test fixtures and official PostgREST instances on the first
# copy. Usage: spec.sh up <postgrest checkout> | spec.sh down
set -eu
PG=goat-rest-spec-db
NET=goat-rest-spec
PW=spec
img=supabase/postgres:17.6.1.136

rest() { # name port [env...]
  name=$1 port=$2
  shift 2
  docker run -d --name "goat-rest-spec-$name" --network $NET -p "127.0.0.1:$port:3000" \
    -e PGRST_DB_URI="postgres://authenticator:$PW@$PG:5432/spec_a" \
    -e PGRST_JWT_SECRET=reallyreallyreallyreallyverysafe -e PGRST_DB_ANON_ROLE=postgrest_test_anonymous \
    -e PGRST_DB_SCHEMAS=test -e PGRST_DB_EXTRA_SEARCH_PATH= -e PGRST_DB_PRE_REQUEST=test.switch_role \
    -e PGRST_DB_TX_END=rollback-allow-override "$@" postgrest/postgrest:v14.18 >/dev/null
}

case "$1" in
up)
  fx=$2/test
  docker network create $NET >/dev/null
  docker run -d --name $PG --network $NET -p 127.0.0.1:5455:5432 -e POSTGRES_PASSWORD=$PW $img >/dev/null
  until docker exec $PG psql -U supabase_admin -h 127.0.0.1 -c 'select 1' postgres >/dev/null 2>&1; do sleep 1; done
  docker cp "$fx" $PG:/tmp/test >/dev/null
  # file_fdw reads the CSV from /tmp.
  docker exec $PG psql -q -U supabase_admin -d postgres -c "ALTER ROLE authenticator RESET ALL" \
    -c "ALTER ROLE authenticator PASSWORD '$PW'" -c "CREATE DATABASE spec_a TEMPLATE template0"
  docker exec $PG psql -q -U supabase_admin -d spec_a -v PGUSER=authenticator -f /tmp/test/spec/fixtures/load.sql >/dev/null
  docker exec $PG psql -q -U supabase_admin -d postgres -c "CREATE DATABASE spec_b TEMPLATE spec_a" \
    -c "ALTER DATABASE spec_b SET request.jwt.claim.id = '-1'"
  for d in spec_a spec_b; do docker exec $PG psql -q -U supabase_admin -d $d -c ANALYZE; done
  rest base 8121
  rest aggregates 8122 -e PGRST_DB_AGGREGATES_ENABLED=true
  rest plan 8123 -e PGRST_DB_PLAN_ENABLED=true
  rest limited 8124 -e PGRST_DB_MAX_ROWS=2
  rest schemas 8125 -e PGRST_DB_SCHEMAS='v1,v2,SPECIAL "@/\#~_-'
  rest paths 8126 -e PGRST_DB_EXTRA_SEARCH_PATH='public,extensions,EXTRA "@/\#~_-'
  rest unicode 8127 -e LANG=C.UTF-8 -e PGRST_DB_SCHEMAS=تست
  rest root 8128 -e PGRST_DB_ROOT_SPEC=root
  rest openapi 8129 -e PGRST_OPENAPI_MODE=ignore-privileges -e PGRST_OPENAPI_SECURITY_ACTIVE=true \
    -e PGRST_OPENAPI_SERVER_PROXY_URI=https://postgrest.com/openapi.json
  rest noopenapi 8130 -e PGRST_OPENAPI_MODE=disabled -e PGRST_JWT_AUD=youraudience
  ;;
down)
  docker ps -aq --filter name=goat-rest-spec | xargs docker rm -fv >/dev/null
  docker network rm $NET >/dev/null
  ;;
esac
