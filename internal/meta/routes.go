package meta

// query is the schema of a query string.
func query(names ...string) *schema {
	s := &schema{typ: "object"}
	for _, n := range names {
		t := str
		switch n {
		case "limit", "offset":
			t = integer
		case "include_system_schemas", "include_columns", "cascade":
			t = boolean
		}
		s.props = append(s.props, prop{n, t})
	}
	return s
}

var (
	pageQuery    = query("limit", "offset")
	schemasQuery = query("include_system_schemas", "included_schemas", "excluded_schemas", "limit", "offset")
	columnsQuery = query("include_system_schemas", "included_schemas", "excluded_schemas", "limit", "offset", "include_columns")
	cascadeQuery = query("cascade")
)

func get(path string, query *schema, run func(*request) (any, error)) route {
	return route{method: "GET", path: path, query: query, fail: 500, run: run}
}

func getOne(path string, run func(*request) (any, error)) route {
	return route{method: "GET", path: path, fail: 404, run: run}
}

func post(path string, body *schema, run func(*request) (any, error)) route {
	return route{method: "POST", path: path, body: body, fail: 400, run: run}
}

func patch(path string, body *schema, run func(*request) (any, error)) route {
	return route{method: "PATCH", path: path, body: body, fail: 400, missing: true, run: run}
}

func del(path string, query *schema, run func(*request) (any, error)) route {
	return route{method: "DELETE", path: path, query: query, fail: 400, missing: true, run: run}
}

var routes []route

func init() {
	routes = []route{
		get("/column-privileges", schemasQuery, listPrivileges("column_privileges")),
		post("/column-privileges", arrayOf(columnGrant), changeColumnPrivileges("grant", "to")),
		{method: "DELETE", path: "/column-privileges", body: arrayOf(columnRevoke), fail: 400, missing: true, run: changeColumnPrivileges("revoke", "from")},
		get("/table-privileges", schemasQuery, listPrivileges("table_privileges")),
		post("/table-privileges", arrayOf(tableGrant), changeTablePrivileges("grant", "to")),
		{method: "DELETE", path: "/table-privileges", body: arrayOf(tableRevoke), fail: 400, missing: true, run: changeTablePrivileges("revoke", "from")},

		get("/columns", schemasQuery, listColumns),
		{method: "GET", path: "/columns/{column}", query: query("include_system_schemas", "limit", "offset"), fail: 400, missing: true, run: getColumn},
		{method: "POST", path: "/columns", body: columnCreate, fail: 400, missing: true, run: createColumn},
		patch("/columns/{column}", columnUpdate, updateColumn),
		del("/columns/{column}", nil, deleteColumn),

		get("/config", nil, listAll("config")),
		get("/config/version", nil, getVersion),

		get("/extensions", nil, listAll("extensions")),
		getOne("/extensions/{name}", getExtension),
		post("/extensions", nil, createExtension),
		patch("/extensions/{name}", nil, updateExtension),
		del("/extensions/{name}", nil, deleteExtension),

		get("/foreign-tables", query("limit", "offset", "include_columns"), listForeignTables),
		getOne("/foreign-tables/{id}", retrieve(foreignTables)),
		get("/materialized-views", query("included_schemas", "excluded_schemas", "limit", "offset", "include_columns"), listMaterializedViews),
		getOne("/materialized-views/{id}", retrieve(materializedViews)),
		get("/views", columnsQuery, listViews),
		getOne("/views/{id}", retrieve(views)),

		get("/functions", nil, listInSchemas("functions")),
		getOne("/functions/{id}", retrieve(functions)),
		post("/functions", nil, createFunction),
		patch("/functions/{id}", nil, updateFunction),
		del("/functions/{id}", nil, remove(functions, dropFunction)),

		get("/indexes", nil, listInSchemas("indexes")),
		getOne("/indexes/{id}", retrieve(indexes)),

		get("/policies", nil, listInSchemas("policies")),
		getOne("/policies/{id}", retrieve(policies)),
		post("/policies", nil, createPolicy),
		patch("/policies/{id}", nil, updatePolicy),
		del("/policies/{id}", nil, remove(policies, dropPolicy)),

		get("/publications", nil, listAll("publications")),
		getOne("/publications/{id}", retrieve(publications)),
		post("/publications", publicationCreate, createPublication),
		patch("/publications/{id}", nil, updatePublication),
		del("/publications/{id}", nil, remove(publications, dropPublication)),

		post("/query", nil, runQuery),
		post("/query/format", &schema{typ: "object", required: []string{"query"}, props: []prop{{"query", str}}}, formatQuery),
		post("/query/parse", nil, parseQueryText),
		post("/query/deparse", nil, needsParser),

		get("/roles", &schema{typ: "object", props: []prop{{"limit", str}, {"offset", str}}}, listRoles),
		getOne("/roles/{id}", retrieve(roles)),
		post("/roles", roleCreate, createRole),
		patch("/roles/{id}", roleUpdate, updateRole),
		del("/roles/{id}", nil, remove(roles, dropRole)),

		get("/schemas", query("include_system_schemas", "limit", "offset"), listSchemas),
		getOne("/schemas/{id}", retrieve(schemaRes)),
		post("/schemas", schemaCreate, createSchema),
		patch("/schemas/{id}", schemaUpdate, updateSchema),
		del("/schemas/{id}", cascadeQuery, remove(schemaRes, dropSchema)),

		get("/tables", columnsQuery, listTables),
		getOne("/tables/{id}", retrieve(tables)),
		post("/tables", tableCreate, createTable),
		patch("/tables/{id}", tableUpdate, updateTable),
		del("/tables/{id}", cascadeQuery, remove(tables, dropTable)),

		get("/triggers", nil, listInSchemas("triggers")),
		getOne("/triggers/{id}", retrieve(triggers)),
		post("/triggers", nil, createTrigger),
		patch("/triggers/{id}", nil, updateTrigger),
		del("/triggers/{id}", nil, remove(triggers, dropTrigger)),

		get("/types", nil, listTypes),

		{method: "GET", path: "/generators/typescript", fail: 500, run: generator(typescript)},
		{method: "GET", path: "/generators/go", fail: 500, run: generator(golang)},
		{method: "GET", path: "/generators/swift", fail: 500, run: generator(swift)},
		{method: "GET", path: "/generators/python", fail: 500, run: generator(python)},
	}
}
