package lite

import (
	"maps"
	"slices"
	"strings"

	litedb "gobibase/internal/lite/db"
)

func tables(s *litedb.Schema) []Table {
	out := []Table{}
	for _, name := range slices.Sorted(maps.Keys(s.Tables)) {
		if strings.HasPrefix(name, "gobibase.") {
			continue
		}
		t := s.Tables[name]
		x := Table{Name: name, View: t.View, RLS: t.RLS, Columns: []Column{}, ForeignKeys: t.FKs, Grants: map[string][]string{}}
		for _, c := range t.Columns {
			x.Columns = append(x.Columns, Column{Name: c.Name, Type: c.Decl, PGType: c.PGType, Nullable: !c.NotNull, Default: c.Default,
				Generated: c.Generated, PrimaryKey: slices.Contains(t.PK, c.Name)})
		}
		for role, privs := range s.Grants(name) {
			for _, p := range slices.Sorted(maps.Keys(privs)) {
				if privs[p] {
					x.Grants[role] = append(x.Grants[role], p)
				}
			}
		}
		out = append(out, x)
	}
	return out
}
