package rest

import (
	"slices"
	"strings"
)

// Errors about things missing from the schema cache, with their hints.

func (c *schemaCache) errNoTable(t qi) *apiError {
	var names []string
	for k := range c.tables {
		if k.schema == t.schema {
			names = append(names, k.name)
		}
	}
	slices.Sort(names)
	e := &apiError{status: 404, Code: "PGRST205", Message: "Could not find the table '" + t.schema + "." + t.name + "' in the schema cache"}
	if s, _ := fuzzyBest(names, t.name, 0.75); s != "" {
		e.Hint = "Perhaps you meant the table '" + t.schema + "." + s + "'"
	}
	return e
}

func (c *schemaCache) errNoRel(schema, parent, child string, hint *string) *apiError {
	det := "Searched for a foreign key relationship between '" + parent + "' and '" + child
	if hint != nil {
		det += "' using the hint '" + *hint
	}
	e := &apiError{status: 400, Code: "PGRST200",
		Message: "Could not find a relationship between '" + parent + "' and '" + child + "' in the schema cache",
		Details: det + "' in the schema '" + schema + "', but no matches were found."}
	wrong, best, score := child, "", 0.0
	if rs, ok := c.rels[relKey{qi{schema, parent}, schema}]; ok {
		var names []string
		for _, r := range rs {
			names = append(names, r.ftable.name)
		}
		if best, score = fuzzyBest(names, child, 0.33); score == 1 {
			best = ""
		}
	} else {
		var names []string
		for k := range c.rels {
			if k.schema == schema {
				names = append(names, k.table.name)
			}
		}
		slices.Sort(names)
		wrong = parent
		best, _ = fuzzyBest(names, parent, 0.33)
	}
	if best != "" {
		e.Hint = "Perhaps you meant '" + best + "' instead of '" + wrong + "'."
	}
	return e
}

func colNames(ps []colPair, i int) string {
	out := make([]string, len(ps))
	for j, p := range ps {
		out[j] = p[i]
	}
	return "(" + strings.Join(out, ", ") + ")"
}

func errAmbiguousRel(parent, child string, rels []*relationship) *apiError {
	type detail struct {
		Cardinality  string `json:"cardinality"`
		Embedding    string `json:"embedding"`
		Relationship string `json:"relationship"`
	}
	kinds := map[cardinality]string{o2m: "one-to-many", m2o: "many-to-one", o2o: "one-to-one", m2m: "many-to-many"}
	var ds []detail
	var hints []string
	for _, r := range rels {
		if r.computed {
			continue
		}
		d := detail{Cardinality: kinds[r.card], Embedding: r.table.name + " with " + r.ftable.name}
		by := r.cons
		if r.card == m2m {
			by = r.jun.table.name
			d.Relationship = by + " using " + r.jun.cons1 + colNames(r.jun.source, 1) + " and " + r.jun.cons2 + colNames(r.jun.target, 1)
		} else {
			d.Relationship = by + " using " + r.table.name + colNames(r.cols, 0) + " and " + r.ftable.name + colNames(r.cols, 1)
		}
		ds = append(ds, d)
		hints = append(hints, "'"+r.ftable.name+"!"+by+"'")
	}
	return &apiError{status: 300, Code: "PGRST201", Details: ds,
		Message: "Could not embed because more than one relationship was found for '" + parent + "' and '" + child + "'",
		Hint:    "Try changing '" + child + "' to one of the following: " + strings.Join(hints, ", ") + ". Find the desired relationship in the 'details' key."}
}

func (c *schemaCache) errNoRoutine(q qi, args []string, content mediaType, post bool) *apiError {
	fn, list := q.schema+"."+q.name, strings.Join(args, ", ")
	msg, det := " without parameters", " without parameters"
	if len(args) > 0 {
		msg, det = "("+list+")", " with parameter "+list
		if len(args) > 1 {
			det = " with parameters " + list
		}
	}
	raw := map[string]string{"text/plain": "text", "text/xml": "xml", mtOctet.name: "bytea"}[content.name]
	if !post {
		raw = ""
	}
	if raw != "" {
		msg, det = "", " with a single unnamed "+raw+" parameter"
	} else if post && content.name == mtJSON.name {
		det += " or with a single unnamed json/jsonb parameter"
	}
	e := &apiError{status: 404, Code: "PGRST202", Message: "Could not find the function " + fn + msg + " in the schema cache",
		Details: "Searched for the function " + fn + det + ", but no matches were found in the schema cache."}
	if raw != "" {
		return e
	}
	var found string
	if same := c.routines[q]; len(same) > 0 {
		key := func(ns []string) string { return "(" + strings.Join(sorted(ns), ", ") + ")" }
		var sets []string
		for _, r := range same {
			var ns []string
			for _, p := range r.Params {
				ns = append(ns, p.Name)
			}
			sets = append(sets, key(ns))
		}
		if found, _ = fuzzyBest(sets, key(args), 0.33); found != "" {
			found = q.name + found
		}
	} else {
		var all []string
		for k := range c.routines {
			if k.schema == q.schema {
				all = append(all, k.name)
			}
		}
		slices.Sort(all)
		found, _ = fuzzyBest(all, q.name, 0.75)
	}
	if found != "" {
		e.Hint = "Perhaps you meant to call the function " + q.schema + "." + found
	}
	return e
}

func sorted(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

func errAmbiguousRoutine(rs []*routine) *apiError {
	var fns []string
	for _, r := range rs {
		var ps []string
		for _, p := range r.Params {
			ps = append(ps, p.Name+" => "+p.Type)
		}
		fns = append(fns, r.Schema+"."+r.Name+"("+strings.Join(ps, ", ")+")")
	}
	return &apiError{status: 300, Code: "PGRST203", Message: "Could not choose the best candidate function between: " + strings.Join(fns, ", "),
		Hint: "Try renaming the parameters or the function itself in the database so function overloading can be resolved"}
}
