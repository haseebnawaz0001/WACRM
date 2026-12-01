package contactquery

// Filtering other tables by their contact (review DUP-09).
//
// Dashboard widgets and the deal board each grew their own filter language for
// "rows whose contact is …", with a column allowlist and no notion of tags,
// custom fields or lifecycle stage. Segments could already say all of that.
// These helpers let any table that references a contact reuse the same filter,
// so a widget on deals can be narrowed to "contacts tagged VIP in the Lead
// stage" exactly the way a segment would be.

// Compile validates a filter and compiles it into a WHERE fragment over the
// contacts table, without the organisation and visibility scope Apply adds.
// An empty filter compiles to an empty fragment.
func Compile(r *Registry, v Viewer, f Filter) (Compiled, error) {
	if f.IsEmpty() {
		return Compiled{}, nil
	}
	if err := Validate(r, f); err != nil {
		return Compiled{}, err
	}
	return compileNode(r, f, v)
}

// MatchingContacts restricts another table to rows whose contact matches a
// filter: `<column> IN (SELECT contacts.id FROM contacts WHERE …)`.
//
// column must come from code, never from a request, because it is
// interpolated. The subquery is scoped to the viewer's organisation, to live
// contacts, and to what the viewer may see (Scope), so this is the same
// question Apply answers, asked from another table. An empty filter returns an
// empty fragment: no restriction at all.
func MatchingContacts(column string, r *Registry, v Viewer, f Filter) (Compiled, error) {
	compiled, err := Compile(r, v, f)
	if err != nil || compiled.SQL == "" {
		return Compiled{}, err
	}

	sql := column + ` IN (SELECT contacts.id FROM contacts
		WHERE contacts.organization_id = ? AND contacts.deleted_at IS NULL`
	args := []any{v.OrgID}
	if scope := Scope(v); scope.SQL != "" {
		sql += " AND " + scope.SQL
		args = append(args, scope.Args...)
	}
	sql += " AND " + compiled.SQL + ")"
	args = append(args, compiled.Args...)
	return Compiled{SQL: sql, Args: args}, nil
}
