// Package queryrunner provides SQL query validation to ensure queries are safe
// and read-only. It prevents SQL injection and enforces security policies.
package queryrunner

import (
	"encoding/json"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"github.com/pgquerynarrative/pgquerynarrative/internal/errors"
)

// Validator validates SQL queries to ensure they are safe to execute.
// It enforces:
//   - Read-only queries (SELECT/WITH, or EXPLAIN of a SELECT/WITH)
//   - Single statement execution
//   - Allowed schemas only
//   - No dangerous statement types in the parse tree
type Validator struct {
	allowedSchemas map[string]bool // Set of allowed schema names (lowercase)
	maxQueryLength int             // Maximum query length in bytes
	enforceSchemas bool            // When true, schema checks run even if the allowlist is empty
}

// NewValidator creates a new query validator with the specified configuration.
//
// Parameters:
//   - allowedSchemas: List of schema names that queries are allowed to access
//   - maxQueryLength: Maximum query length in bytes (prevents DoS)
//
// Returns a configured Validator instance.
func NewValidator(allowedSchemas []string, maxQueryLength int) *Validator {
	// Build schema map for O(1) lookup
	schemaMap := make(map[string]bool, len(allowedSchemas))
	for _, schema := range allowedSchemas {
		schemaMap[strings.ToLower(schema)] = true
	}

	return &Validator{
		allowedSchemas: schemaMap,
		maxQueryLength: maxQueryLength,
		enforceSchemas: len(allowedSchemas) > 0,
	}
}

// ValidateForSchemas clones the validator's non-schema settings for a request-
// specific schema allowlist and returns the derived validator.
// Schema enforcement is always enabled for request overrides so an empty tenant
// allowlist cannot silently disable checks.
func (v *Validator) ValidateForSchemas(allowedSchemas []string) *Validator {
	var maxLen int
	if v != nil {
		maxLen = v.maxQueryLength
	}
	derived := NewValidator(allowedSchemas, maxLen)
	derived.enforceSchemas = true
	return derived
}

// Validate checks if a SQL query is safe to execute.
type parseTree struct {
	Stmts []struct {
		Stmt map[string]interface{} `json:"stmt"`
	} `json:"stmts"`
}

var disallowedASTNodes = map[string]struct{}{
	"InsertStmt":        {},
	"UpdateStmt":        {},
	"DeleteStmt":        {},
	"MergeStmt":         {},
	"TruncateStmt":      {},
	"CopyStmt":          {},
	"DoStmt":            {},
	"CallStmt":          {},
	"ExecuteStmt":       {},
	"DeclareCursorStmt": {},
	"CreateStmt":        {},
	"CreateTableAsStmt": {},
	"DropStmt":          {},
	"AlterTableStmt":    {},
	"IndexStmt":         {},
	"ViewStmt":          {},
	"GrantStmt":         {},
	"VacuumStmt":        {},
}

// Validation rules:
//   - Query length must not exceed maxQueryLength
//   - Must be a single statement
//   - Must be a top-level SELECT/WITH SELECT, or EXPLAIN of one
//   - Must reject write/unsafe statements in nested CTE/subquery contexts
//   - Must only reference allowed schemas
//
// Parameters:
//   - sql: SQL query string to validate
//
// Returns:
//   - nil if query is valid
//   - Error describing why the query is invalid
func (v *Validator) Validate(sql string) error {
	// Check query length
	if len(sql) > v.maxQueryLength {
		return errors.ErrQueryTooLong
	}

	// Normalize query: trim whitespace
	trimmed := strings.TrimSpace(sql)
	if trimmed == "" {
		return errors.ErrOnlySelectAllowed
	}

	treeJSON, err := pg_query.ParseToJSON(trimmed)
	if err != nil {
		return errors.ErrSyntaxError
	}

	var tree parseTree
	if err := json.Unmarshal([]byte(treeJSON), &tree); err != nil {
		return errors.ErrOnlySelectAllowed
	}

	if len(tree.Stmts) == 0 { // nothing but comments, like an empty string
		return errors.ErrOnlySelectAllowed
	}
	if len(tree.Stmts) != 1 {
		return errors.ErrMultipleStatements
	}
	if len(tree.Stmts[0].Stmt) == 0 {
		return errors.ErrOnlySelectAllowed
	}

	readOnlyQuery, err := extractReadOnlyQuery(tree.Stmts[0].Stmt)
	if err != nil {
		return err
	}

	// Reject writes/unsafe statements that can be nested inside CTEs/subqueries.
	if containsDisallowedNodes(readOnlyQuery) {
		return errors.ErrDisallowedKeyword
	}

	// SELECT ... INTO creates a table. Its parse-tree representation is a field
	// key, not a node type, so it needs its own check.
	if hasIntoClause(readOnlyQuery) {
		return errors.ErrSelectIntoNotAllowed
	}

	// FOR UPDATE / FOR SHARE take row locks and are not read-only.
	if _, locked := findFirstByKey(readOnlyQuery, "LockingClause"); locked {
		return errors.ErrLockingClauseNotAllowed
	}

	// The schema allowlist below governs table references. Apply the function
	// policy too, so a disallowed schema cannot be reached through a FuncCall
	// and side-effecting functions are rejected inside the read-only wrapper.
	if err := v.checkFunctionPolicy(readOnlyQuery); err != nil {
		return err
	}

	// Check schema access when schema restrictions are configured or explicitly enforced.
	if v.enforceSchemas || len(v.allowedSchemas) > 0 {
		cteNames := collectCTENames(readOnlyQuery)
		if hasUnqualifiedTables(readOnlyQuery, cteNames) {
			return errors.ErrUnqualifiedTable
		}
		for _, schemaName := range collectSchemaNames(readOnlyQuery) {
			if !v.allowedSchemas[schemaName] {
				return errors.ErrSchemaNotAllowed
			}
		}
	}

	return nil
}

// extractReadOnlyQuery returns the SelectStmt subtree to validate.
// Top-level SELECT/WITH queries and EXPLAIN (including FORMAT JSON) of a SELECT are allowed.
func extractReadOnlyQuery(rootStmt map[string]interface{}) (interface{}, error) {
	if rootSelect, ok := rootStmt["SelectStmt"]; ok {
		return rootSelect, nil
	}

	explain, ok := rootStmt["ExplainStmt"]
	if !ok {
		return nil, errors.ErrOnlySelectAllowed
	}

	explainMap, ok := explain.(map[string]interface{})
	if !ok {
		return nil, errors.ErrOnlySelectAllowed
	}

	if err := validateExplainOptionNodes(explainMap["options"]); err != nil {
		return nil, err
	}

	query, ok := explainMap["query"].(map[string]interface{})
	if !ok || len(query) == 0 {
		return nil, errors.ErrOnlySelectAllowed
	}

	rootSelect, ok := query["SelectStmt"]
	if !ok {
		return nil, errors.ErrOnlySelectAllowed
	}

	return rootSelect, nil
}

// validateExplainOptionNodes rejects user-supplied EXPLAIN options in the JSON
// parse tree. Only FORMAT JSON is tolerated; ANALYZE, BUFFERS, VERBOSE and
// non-JSON formats must be requested through the explain endpoint so server
// policy (e.g. SECURITY_EXPLAIN_ANALYZE_ENABLED) cannot be bypassed.
func validateExplainOptionNodes(options interface{}) error {
	if options == nil {
		return nil
	}
	list, ok := options.([]interface{})
	if !ok {
		return errors.ErrExplainOptionsNotAllowed
	}
	for _, item := range list {
		wrapper, ok := item.(map[string]interface{})
		if !ok {
			return errors.ErrExplainOptionsNotAllowed
		}
		def, ok := wrapper["DefElem"].(map[string]interface{})
		if !ok {
			return errors.ErrExplainOptionsNotAllowed
		}
		name, _ := def["defname"].(string)
		if !strings.EqualFold(name, "format") {
			return errors.ErrExplainOptionsNotAllowed
		}
		if !strings.EqualFold(defElemJSONStringValue(def), "json") {
			return errors.ErrExplainOptionsNotAllowed
		}
	}
	return nil
}

func defElemJSONStringValue(def map[string]interface{}) string {
	arg, ok := def["arg"].(map[string]interface{})
	if !ok {
		return ""
	}
	str, ok := arg["String"].(map[string]interface{})
	if !ok {
		return ""
	}
	val, _ := str["sval"].(string)
	return val
}

func containsDisallowedNodes(node interface{}) bool {
	switch n := node.(type) {
	case map[string]interface{}:
		for key, value := range n {
			if _, blocked := disallowedASTNodes[key]; blocked {
				return true
			}
			if containsDisallowedNodes(value) {
				return true
			}
		}
	case []interface{}:
		for _, item := range n {
			if containsDisallowedNodes(item) {
				return true
			}
		}
	}
	return false
}

// findFirstByKey returns the first value stored under key anywhere in the parse
// tree. It serves both kinds of lookup this validator needs: node-type keys
// (a "LockingClause" wrapper) and plain field keys ("intoClause"), which node
// type names alone cannot express.
func findFirstByKey(node interface{}, want string) (interface{}, bool) {
	switch n := node.(type) {
	case map[string]interface{}:
		if v, ok := n[want]; ok {
			return v, true
		}
		for _, value := range n {
			if v, ok := findFirstByKey(value, want); ok {
				return v, true
			}
		}
	case []interface{}:
		for _, item := range n {
			if v, ok := findFirstByKey(item, want); ok {
				return v, true
			}
		}
	}
	return nil, false
}

func collectSchemaNamesInto(node interface{}, out map[string]struct{}) {
	switch n := node.(type) {
	case map[string]interface{}:
		for key, value := range n {
			if key == "RangeVar" {
				if rangeVar, ok := value.(map[string]interface{}); ok {
					if schemaVal, ok := rangeVar["schemaname"].(string); ok {
						schema := strings.ToLower(strings.TrimSpace(schemaVal))
						if schema != "" {
							out[schema] = struct{}{}
						}
					}
				}
				continue
			}
			collectSchemaNamesInto(value, out)
		}
	case []interface{}:
		for _, item := range n {
			collectSchemaNamesInto(item, out)
		}
	}
}

func collectSchemaNames(node interface{}) []string {
	schemaSet := make(map[string]struct{})
	collectSchemaNamesInto(node, schemaSet)

	out := make([]string, 0, len(schemaSet))
	for schema := range schemaSet {
		out = append(out, schema)
	}
	return out
}

func hasUnqualifiedTables(node interface{}, cteNames map[string]struct{}) bool {
	found := false
	collectUnqualifiedTables(node, cteNames, &found)
	return found
}

func collectCTENames(node interface{}) map[string]struct{} {
	out := make(map[string]struct{})
	collectCTENamesInto(node, out)
	return out
}

func collectCTENamesInto(node interface{}, out map[string]struct{}) {
	switch n := node.(type) {
	case map[string]interface{}:
		for key, value := range n {
			if key == "CommonTableExpr" {
				if cte, ok := value.(map[string]interface{}); ok {
					if name, ok := cte["ctename"].(string); ok {
						out[strings.ToLower(strings.TrimSpace(name))] = struct{}{}
					}
				}
			}
			collectCTENamesInto(value, out)
		}
	case []interface{}:
		for _, item := range n {
			collectCTENamesInto(item, out)
		}
	}
}

func collectUnqualifiedTables(node interface{}, cteNames map[string]struct{}, found *bool) {
	if *found {
		return
	}
	switch n := node.(type) {
	case map[string]interface{}:
		for key, value := range n {
			if key == "RangeVar" {
				if rangeVar, ok := value.(map[string]interface{}); ok {
					schemaVal, _ := rangeVar["schemaname"].(string)
					if strings.TrimSpace(schemaVal) == "" {
						relName, _ := rangeVar["relname"].(string)
						if _, isCTE := cteNames[strings.ToLower(strings.TrimSpace(relName))]; isCTE {
							continue
						}
						*found = true
						return
					}
				}
				continue
			}
			collectUnqualifiedTables(value, cteNames, found)
		}
	case []interface{}:
		for _, item := range n {
			collectUnqualifiedTables(item, cteNames, found)
		}
	}
}

// deniedFunctions are rejected by bare name regardless of the schema they
// resolve in. A read-only transaction blocks writes, but it does not make a
// SELECT side-effect free — these run fine inside one:
//
//   - advisory locks are *session* scoped, so they outlive the transaction and
//     poison the pooled connection they were taken on;
//   - set_config mutates session GUCs on that same pooled connection;
//   - pg_sleep holds a connection for its whole duration;
//   - server-side file and large-object access reads outside the database;
//   - backend/replication control affects the whole server;
//   - dblink, ts_rewrite, crosstab and the query_to_xml family execute a
//     *second*, unvalidated query.
//
// Sequence and large-object writers are listed for an explicit, named error
// even though the read-only transaction would also reject them.
var deniedFunctions = map[string]struct{}{
	// Session-scoped advisory locks (survive COMMIT on a pooled connection).
	"pg_advisory_lock": {}, "pg_advisory_lock_shared": {},
	"pg_advisory_unlock": {}, "pg_advisory_unlock_all": {},
	"pg_advisory_unlock_shared": {},
	"pg_advisory_xact_lock":     {}, "pg_advisory_xact_lock_shared": {},
	"pg_try_advisory_lock": {}, "pg_try_advisory_lock_shared": {},
	"pg_try_advisory_xact_lock": {}, "pg_try_advisory_xact_lock_shared": {},

	// Session/transaction state mutation.
	"set_config": {},

	// Connection-holding.
	"pg_sleep": {}, "pg_sleep_for": {}, "pg_sleep_until": {},

	// Server-side file access.
	"pg_read_file": {}, "pg_read_binary_file": {},
	"pg_ls_dir": {}, "pg_stat_file": {},
	"pg_ls_logdir": {}, "pg_ls_waldir": {}, "pg_ls_tmpdir": {},
	"pg_ls_archive_statusdir": {},
	"pg_ls_logicalsnapdir":    {}, "pg_ls_logicalmapdir": {},
	"pg_ls_replslotdir": {}, "pg_ls_summariesdir": {},
	"pg_current_logfile": {},

	// Large objects (server-side file I/O and writes).
	"lo_import": {}, "lo_export": {}, "lo_create": {}, "lo_unlink": {},
	"lo_put": {}, "lo_from_bytea": {}, "lo_open": {}, "lo_write": {},
	"lowrite": {}, "loread": {},
	// Reading a large object needs no write, only a role that may (SELECT on the object, or
	// lo_compat_privileges), so the readers and cursor functions are named too.
	"lo_get": {}, "lo_close": {}, "lo_creat": {},
	"lo_lseek": {}, "lo_lseek64": {}, "lo_tell": {}, "lo_tell64": {},
	"lo_truncate": {}, "lo_truncate64": {},

	// Sequence mutation.
	"nextval": {}, "setval": {},

	// Backend, WAL and replication control.
	"pg_terminate_backend": {}, "pg_cancel_backend": {},
	"pg_reload_conf": {}, "pg_rotate_logfile": {},
	"pg_switch_wal": {}, "pg_create_restore_point": {}, "pg_promote": {},
	"pg_start_backup": {}, "pg_stop_backup": {},
	"pg_backup_start": {}, "pg_backup_stop": {},
	"pg_create_physical_replication_slot": {},
	"pg_create_logical_replication_slot":  {},
	"pg_copy_physical_replication_slot":   {},
	"pg_copy_logical_replication_slot":    {},
	"pg_drop_replication_slot":            {},
	"pg_logical_slot_get_changes":         {},
	"pg_logical_slot_peek_changes":        {},
	"pg_logical_emit_message":             {},
	"pg_logical_slot_get_binary_changes":  {},
	"pg_logical_slot_peek_binary_changes": {},
	"pg_replication_slot_advance":         {},
	"pg_log_backend_memory_contexts":      {},
	"pg_import_system_collations":         {},
	"pg_replication_origin_create":        {},
	"pg_replication_origin_drop":          {},
	"pg_replication_origin_session_setup": {},
	"pg_replication_origin_session_reset": {},
	"pg_replication_origin_xact_setup":    {},
	"pg_replication_origin_advance":       {},
	"pg_wal_replay_pause":                 {},
	"pg_wal_replay_resume":                {},

	// Asynchronous notification (observable outside the transaction).
	"pg_notify": {},

	// Execute a second, unvalidated query string.
	"query_to_xml": {}, "query_to_xmlschema": {},
	"query_to_xml_and_xmlschema": {},
	"table_to_xml":               {}, "table_to_xmlschema": {},
	"table_to_xml_and_xmlschema": {},
	"cursor_to_xml":              {}, "cursor_to_xmlschema": {},
	// Read every table in a schema or database the role can see, whatever the schema allowlist says.
	"schema_to_xml": {}, "schema_to_xmlschema": {}, "schema_to_xml_and_xmlschema": {},
	"database_to_xml": {}, "database_to_xmlschema": {}, "database_to_xml_and_xmlschema": {},
	// Runs a query string of its own and returns word statistics of the result.
	"ts_stat": {},
	// ts_rewrite(query, 'SELECT target, substitute FROM ...') runs its second argument as a query.
	"ts_rewrite": {},
	// tablefunc: crosstab runs its text arguments as queries; connectby reads a table named by a string.
	"crosstab": {}, "crosstab2": {}, "crosstab3": {}, "crosstab4": {},
	"connectby": {},

	// Every session's in-flight query text, whenever the role holds pg_read_all_stats; the
	// pg_stat_activity view over them is already refused as a pg_catalog relation.
	"pg_stat_get_activity": {}, "pg_stat_get_backend_activity": {},

	// Reach external systems.
	"dblink": {}, "dblink_exec": {}, "dblink_connect": {},
	"dblink_connect_u": {}, "dblink_send_query": {},
	"dblink_open": {}, "dblink_fetch": {},

	// Statistics reset.
	"pg_stat_reset": {}, "pg_stat_reset_shared": {},
	"pg_stat_reset_single_table_counters":    {},
	"pg_stat_reset_single_function_counters": {},
	"pg_stat_statements_reset":               {},
	"pg_stat_reset_slru":                     {},
	"pg_stat_reset_replication_slot":         {},
	"pg_stat_reset_subscription_stats":       {},
	"pg_stat_reset_backend_stats":            {},
}

// functionSchemaAlwaysAllowed are the read-only system catalogs whose functions
// stay callable regardless of the tenant schema allowlist. Anything they expose
// that is *not* read-only is caught by deniedFunctions above.
var functionSchemaAlwaysAllowed = map[string]bool{
	"pg_catalog":         true,
	"information_schema": true,
}

// checkFunctionPolicy walks every FuncCall in the tree and applies two rules:
//
//  1. the bare function name must not be in deniedFunctions, whatever schema it
//     is written with — pg_catalog.pg_advisory_lock(1) is still an advisory lock;
//  2. a schema-qualified call must target an allowed schema (or a read-only
//     system catalog), mirroring the RangeVar rule for tables.
//
// Unqualified names are deliberately NOT required to be schema-qualified the way
// tables are: count(), now() and coalesce() are unqualified in almost every real
// query. They resolve through the analytical role's pinned search_path, which is
// itself restricted to the allowed schemas.
func (v *Validator) checkFunctionPolicy(node interface{}) error {
	var firstErr error
	walkQualifiedRefs(node, func(ref qualifiedRef) bool {
		if ref.Kind == refFunction {
			if _, denied := deniedFunctions[ref.Name]; denied {
				firstErr = errors.ErrFunctionNotAllowed
				return false
			}
		}
		if ref.Schema == "" || functionSchemaAlwaysAllowed[ref.Schema] {
			return true
		}
		if !v.enforceSchemas && len(v.allowedSchemas) == 0 {
			return true
		}
		if v.allowedSchemas[ref.Schema] {
			return true
		}
		// An operator or a type is backed by a function in the same schema, so a
		// qualified reference to either reaches code the schema allowlist is
		// meant to keep out just as a direct call would.
		if ref.Kind == refFunction {
			firstErr = errors.ErrFunctionSchemaNotAllowed
		} else {
			firstErr = errors.ErrSchemaNotAllowed
		}
		return false
	})
	return firstErr
}

// refKind distinguishes what a schema-qualified name in the tree refers to.
type refKind int

const (
	refFunction refKind = iota // FuncCall.funcname
	refOperator                // A_Expr.name  — OPERATOR(schema.+)
	refType                    // TypeName.names — col::schema.type
)

// qualifiedRef is one namespaced reference found in the parse tree, lowercased.
// Schema is "" for an unqualified name.
type qualifiedRef struct {
	Kind   refKind
	Schema string
	Name   string
}

// walkQualifiedRefs invokes fn for every function call, explicit operator and
// type name in the tree. fn returns false to stop the walk, so a rejected query
// does not pay to traverse the rest of its tree — this runs on the read path in
// front of every user SELECT.
//
// Operators and type names are included because both are backed by functions:
// SELECT 1 OPERATOR(other.+) 2 and col::other.t each execute code in "other"
// without ever producing a FuncCall node, so checking FuncCall alone would leave
// the schema allowlist with two more holes of the same shape as the one it was
// extended to close.
func walkQualifiedRefs(node interface{}, fn func(qualifiedRef) bool) bool {
	switch n := node.(type) {
	case map[string]interface{}:
		for key, value := range n {
			m, _ := value.(map[string]interface{})
			switch {
			case key == "FuncCall" && m != nil:
				if schema, name, ok := qualifiedName(m["funcname"]); ok {
					if !fn(qualifiedRef{Kind: refFunction, Schema: schema, Name: name}) {
						return false
					}
				}
			case key == "A_Expr" && m != nil:
				if schema, name, ok := qualifiedName(m["name"]); ok {
					if !fn(qualifiedRef{Kind: refOperator, Schema: schema, Name: name}) {
						return false
					}
				}
			// "typeName" is a field key (TypeCast.typeName holds the struct
			// inline); "TypeName" is the node-type key used where a type name
			// appears as a list element. Both carry the same "names" list.
			case (key == "TypeName" || key == "typeName") && m != nil:
				if schema, name, ok := qualifiedName(m["names"]); ok {
					if !fn(qualifiedRef{Kind: refType, Schema: schema, Name: name}) {
						return false
					}
				}
			}
			if !walkQualifiedRefs(value, fn) {
				return false
			}
		}
	case []interface{}:
		for _, item := range n {
			if !walkQualifiedRefs(item, fn) {
				return false
			}
		}
	}
	return true
}

// qualifiedName extracts (schema, name) from a parse-tree list of String nodes:
// ["count"] unqualified, ["pg_catalog","count"] qualified. A longer list
// (database.schema.object) uses the last two parts. Both are lowercased.
func qualifiedName(v interface{}) (schema, name string, ok bool) {
	parts, isList := v.([]interface{})
	if !isList || len(parts) == 0 {
		return "", "", false
	}
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		wrapper, isMap := p.(map[string]interface{})
		if !isMap {
			continue
		}
		str, isStr := wrapper["String"].(map[string]interface{})
		if !isStr {
			continue
		}
		sval, _ := str["sval"].(string)
		names = append(names, strings.ToLower(strings.TrimSpace(sval)))
	}
	if len(names) == 0 {
		return "", "", false
	}
	name = names[len(names)-1]
	if len(names) >= 2 {
		schema = names[len(names)-2]
	}
	return schema, name, true
}

// hasIntoClause reports whether the SELECT carries an INTO target. SELECT INTO
// creates a table; the read-only transaction would also reject it, but the
// validator claims to enforce read-only semantics and should say so first.
// "intoClause" is a field key in the parse tree, not a node-type key, so it
// cannot be expressed in disallowedASTNodes.
func hasIntoClause(node interface{}) bool {
	v, ok := findFirstByKey(node, "intoClause")
	if !ok {
		return false
	}
	m, isMap := v.(map[string]interface{})
	return isMap && len(m) > 0
}
