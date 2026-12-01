package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/herliansyah/sqlfox/internal/driver"

	sqlite "modernc.org/sqlite"
)

func init() {
	driver.Register("sqlite", &SQLiteDriver{})
}

type SQLiteDriver struct{}

func (d *SQLiteDriver) Name() string {
	return "sqlite"
}

func (d *SQLiteDriver) Connect(ctx context.Context, cfg driver.Config) (driver.Session, error) {
	dsn := cfg.DatabaseName
	if dsn == "" {
		dsn = cfg.Host // Fallback to host if user put path there
	}
	if dsn == "" {
		return nil, fmt.Errorf("sqlite database path cannot be empty")
	}

	isMemory := isMemoryDSN(dsn)
	singleConn := isMemory
	openDSN := dsn
	if !isMemory && !strings.Contains(strings.ToLower(dsn), "_pragma=busy_timeout") {
		if strings.Contains(dsn, "?") {
			openDSN = dsn + "&_pragma=busy_timeout(5000)"
		} else {
			openDSN = dsn + "?_pragma=busy_timeout(5000)"
		}
	}

	db, err := sql.Open("sqlite", openDSN)
	if err != nil {
		db, err = sql.Open("sqlite", dsn)
		if err != nil {
			return nil, fmt.Errorf("failed to open sqlite database: %w", err)
		}
	}

	if isMemory {
		// In-memory SQLite databases are per-connection unless pinned to a single pooled connection.
		db.SetMaxOpenConns(1)
	} else {
		// Bound pool size and ensure every opened connection inherits busy_timeout via DSN pragma.
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(2)
	}

	// Test connection
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		// Fallback to raw DSN if path contained special URI characters.
		if openDSN != dsn {
			db, err = sql.Open("sqlite", dsn)
			if err != nil {
				return nil, fmt.Errorf("failed to open sqlite database: %w", err)
			}
			db.SetMaxOpenConns(1)
			singleConn = true
			if pingErr := db.PingContext(ctx); pingErr != nil {
				db.Close()
				return nil, fmt.Errorf("failed to ping sqlite database: %w", pingErr)
			}
		} else {
			return nil, fmt.Errorf("failed to ping sqlite database: %w", err)
		}
	}

	// Only set busy_timeout by default; avoid forcing WAL mode unconditionally (breaks read-only files and network mounts).
	if !isMemory && !strings.Contains(strings.ToLower(dsn), "mode=ro") {
		var curMode string
		if err := db.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&curMode); err == nil && strings.EqualFold(curMode, "delete") {
			// Best-effort upgrade only if DB is writable; ignore errors on read-only media.
			var ro int
			if err := db.QueryRowContext(ctx, "PRAGMA query_only;").Scan(&ro); err == nil && ro == 0 {
				var mode string
				_ = db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL;").Scan(&mode)
			}
		}
	}
	_, _ = db.ExecContext(ctx, "PRAGMA busy_timeout = 5000;")

	return &SQLiteSession{
		db:         db,
		dsn:        dsn,
		singleConn: singleConn,
		queries:    make(map[string]context.CancelFunc),
	}, nil
}

type SQLiteSession struct {
	db         *sql.DB
	dsn        string
	singleConn bool // pool capped at one physical connection; pinning would starve nested reads
	mu         sync.Mutex
	queries    map[string]context.CancelFunc
	queryCount atomic.Int64
}

func (s *SQLiteSession) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	err := s.db.PingContext(ctx)
	return time.Since(start), err
}

func (s *SQLiteSession) ServerInfo(ctx context.Context) (*driver.ServerInfo, error) {
	var version string
	if err := s.db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
		return nil, err
	}
	return &driver.ServerInfo{
		Version:     "SQLite " + version,
		UptimeSec:   0,
		ActiveConns: 1,
	}, nil
}

func (s *SQLiteSession) QueryStream(ctx context.Context, querySQL string, limit int) (driver.RowStream, error) {
	return s.QueryStreamArgs(ctx, querySQL, limit)
}

func (s *SQLiteSession) QueryStreamArgs(ctx context.Context, querySQL string, limit int, args ...any) (driver.RowStream, error) {
	s.queryCount.Add(1)
	// Apply implicit safe limit if query is a SELECT without LIMIT
	querySQL = driver.ApplyLimitClause(querySQL, limit)

	queryID := driver.QueryIDFromContext(ctx)
	if queryID != "" {
		ctx, cancel := context.WithCancel(ctx)
		s.mu.Lock()
		s.queries[queryID] = cancel
		s.mu.Unlock()
		cleanup := func() {
			s.mu.Lock()
			delete(s.queries, queryID)
			s.mu.Unlock()
			cancel()
		}
		rows, err := s.db.QueryContext(ctx, querySQL, args...)
		if err != nil {
			cleanup()
			return nil, err
		}
		colTypes, err := rows.ColumnTypes()
		if err != nil {
			rows.Close()
			cleanup()
			return nil, err
		}
		cols := driver.ColumnsFromTypes(colTypes)
		return driver.NewSQLRowStream(rows, cols, cleanup), nil
	}

	rows, err := s.db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, err
	}

	colTypes, err := rows.ColumnTypes()
	if err != nil {
		rows.Close()
		return nil, err
	}

	cols := driver.ColumnsFromTypes(colTypes)

	return driver.NewSQLRowStream(rows, cols), nil
}

func (s *SQLiteSession) Exec(ctx context.Context, querySQL string, args ...any) (*driver.ExecResult, error) {
	s.queryCount.Add(1)
	start := time.Now()
	queryID := driver.QueryIDFromContext(ctx)
	if queryID != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		s.mu.Lock()
		s.queries[queryID] = cancel
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.queries, queryID)
			s.mu.Unlock()
			cancel()
		}()
	}
	res, err := s.db.ExecContext(ctx, querySQL, args...)
	if err != nil {
		return nil, err
	}

	rowsAffected, _ := res.RowsAffected()
	lastInsertID, _ := res.LastInsertId()

	return &driver.ExecResult{
		RowsAffected: rowsAffected,
		LastInsertID: lastInsertID,
		ExecutionMs:  time.Since(start).Milliseconds(),
		Message:      fmt.Sprintf("Query executed successfully. %d rows affected.", rowsAffected),
	}, nil
}

type sqliteTx struct {
	tx *sql.Tx
}

func (t *sqliteTx) Exec(ctx context.Context, query string, args ...any) (*driver.ExecResult, error) {
	start := time.Now()
	res, err := t.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	ra, _ := res.RowsAffected()
	li, _ := res.LastInsertId()
	return &driver.ExecResult{
		RowsAffected: ra,
		LastInsertID: li,
		ExecutionMs:  time.Since(start).Milliseconds(),
		Message:      fmt.Sprintf("Query executed successfully. %d rows affected.", ra),
	}, nil
}

func (t *sqliteTx) ExecRaw(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := t.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (t *sqliteTx) Commit() error   { return t.tx.Commit() }
func (t *sqliteTx) Rollback() error { return t.tx.Rollback() }

func (t *sqliteTx) QueryStream(ctx context.Context, querySQL string, limit int) (driver.RowStream, error) {
	querySQL = driver.ApplyLimitClause(querySQL, limit)

	rows, err := t.tx.QueryContext(ctx, querySQL)
	if err != nil {
		return nil, err
	}

	colTypes, err := rows.ColumnTypes()
	if err != nil {
		rows.Close()
		return nil, err
	}

	cols := driver.ColumnsFromTypes(colTypes)

	return driver.NewSQLRowStream(rows, cols), nil
}

func (s *SQLiteSession) BeginTx(ctx context.Context) (driver.TxSession, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return &sqliteTx{tx: tx}, nil
}

func (s *SQLiteSession) InspectSchema(ctx context.Context, dbName string) (*driver.SchemaMetadata, error) {
	// In SQLite, dbName is typically 'main'.
	// IMPORTANT: Never nest open *sql.Rows while issuing additional s.db.QueryContext calls;
	// on :memory: / single-connection pools (MaxOpenConns=1) nested queries deadlock permanently.
	tablesQuery := `
	SELECT name, type FROM sqlite_master 
	WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite_%'
	ORDER BY name ASC;
	`
	rows, err := s.db.QueryContext(ctx, tablesQuery)
	if err != nil {
		return nil, err
	}

	type rawTable struct {
		name      string
		tableType string
	}
	var rawTables []rawTable
	for rows.Next() {
		var name, tableType string
		if err := rows.Scan(&name, &tableType); err != nil {
			rows.Close()
			return nil, err
		}
		rawTables = append(rawTables, rawTable{name: name, tableType: tableType})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	var tables []driver.TableMetadata
	for _, rt := range rawTables {
		name := rt.name
		tbl := driver.TableMetadata{
			Name: name,
			Type: strings.ToUpper(rt.tableType),
		}

		// Inspect Columns via PRAGMA table_info
		colRows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", quoteIdentifier(name)))
		if err == nil {
			for colRows.Next() {
				var cid, notnull, pk int
				var colName, colType string
				var dfltValue sql.NullString
				if err := colRows.Scan(&cid, &colName, &colType, &notnull, &dfltValue, &pk); err == nil {
					tbl.Columns = append(tbl.Columns, driver.ColumnMetadata{
						Name:         colName,
						Type:         colType,
						IsNullable:   notnull == 0,
						IsPrimaryKey: pk > 0,
						DefaultValue: dfltValue.String,
					})
				}
			}
			colRows.Close()
		}

		// Inspect Indexes via PRAGMA index_list (collect first, close rows, then query PRAGMA index_info)
		var pendingIndexes []driver.IndexMetadata
		idxRows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA index_list(%s)", quoteIdentifier(name)))
		if err == nil {
			for idxRows.Next() {
				var seq, unique int
				var idxName, origin, partial string
				if err := idxRows.Scan(&seq, &idxName, &unique, &origin, &partial); err == nil {
					pendingIndexes = append(pendingIndexes, driver.IndexMetadata{
						Name:     idxName,
						IsUnique: unique == 1,
						Type:     "BTREE",
					})
				}
			}
			idxRows.Close()
		}
		for i := range pendingIndexes {
			if cRows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA index_info(%s)", quoteIdentifier(pendingIndexes[i].Name))); err == nil {
				for cRows.Next() {
					var seqno, cid int
					var cname string
					if err := cRows.Scan(&seqno, &cid, &cname); err == nil && cname != "" {
						pendingIndexes[i].Columns = append(pendingIndexes[i].Columns, cname)
					}
				}
				cRows.Close()
			}
		}
		tbl.Indexes = pendingIndexes

		// Inspect foreign keys
		fkRows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA foreign_key_list(%s)", quoteIdentifier(name)))
		if err == nil {
			for fkRows.Next() {
				var id, seq int
				var refTable, fromCol, toCol, onUpdate, onDelete, match string
				if err := fkRows.Scan(&id, &seq, &refTable, &fromCol, &toCol, &onUpdate, &onDelete, &match); err == nil {
					tbl.ForeignKeys = append(tbl.ForeignKeys, driver.ForeignKeyMetadata{
						Name:             fmt.Sprintf("fk_%s_%s", name, fromCol),
						Column:           fromCol,
						ReferencedTable:  refTable,
						ReferencedColumn: toCol,
						OnDelete:         onDelete,
						OnUpdate:         onUpdate,
					})
				}
			}
			fkRows.Close()
		}

		tables = append(tables, tbl)
	}

	// Inspect Triggers via sqlite_master
	var triggers []driver.TriggerMetadata
	trigRows, err := s.db.QueryContext(ctx, `
		SELECT name, tbl_name, IFNULL(sql, '') 
		FROM sqlite_master 
		WHERE type = 'trigger' AND name NOT LIKE 'sqlite_%'
		ORDER BY name ASC;
	`)
	if err == nil {
		defer trigRows.Close()
		for trigRows.Next() {
			var tName, tblName, tSQL string
			if err := trigRows.Scan(&tName, &tblName, &tSQL); err == nil {
				timing := "AFTER"
				event := "INSERT"
				upperSQL := strings.ToUpper(tSQL)
				if strings.Contains(upperSQL, "BEFORE") {
					timing = "BEFORE"
				} else if strings.Contains(upperSQL, "INSTEAD OF") {
					timing = "INSTEAD OF"
				}
				if strings.Contains(upperSQL, "DELETE") {
					event = "DELETE"
				} else if strings.Contains(upperSQL, "UPDATE") {
					event = "UPDATE"
				}
				triggers = append(triggers, driver.TriggerMetadata{
					Name:      tName,
					Table:     tblName,
					Timing:    timing,
					Event:     event,
					Statement: tSQL,
				})
			}
		}
	}

	return &driver.SchemaMetadata{
		DatabaseName: "main",
		Databases:    []string{"main"},
		Tables:       tables,
		Triggers:     triggers,
	}, nil
}

// InspectFastCatalog returns tables and columns for SQLite.
func (s *SQLiteSession) InspectFastCatalog(ctx context.Context) (map[string][]driver.TableMetadata, error) {
	schema, err := s.InspectSchema(ctx, "main")
	if err != nil {
		return nil, err
	}
	return map[string][]driver.TableMetadata{
		"main": schema.Tables,
	}, nil
}

func (s *SQLiteSession) SelectDatabase(ctx context.Context, dbName string) error {
	return nil
}

func (s *SQLiteSession) GetTableDDL(ctx context.Context, tableName string) (string, error) {
	var sqlStr sql.NullString
	err := s.db.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE name = ?", tableName).Scan(&sqlStr)
	if err != nil {
		return "", err
	}
	ddl := strings.TrimSpace(sqlStr.String)
	if ddl == "" {
		return "", nil
	}
	if !strings.HasSuffix(ddl, ";") {
		ddl += ";"
	}
	idxRows, idxErr := s.db.QueryContext(ctx, "SELECT sql FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND sql IS NOT NULL", tableName)
	if idxErr == nil {
		defer idxRows.Close()
		var idxDDLs []string
		for idxRows.Next() {
			var idxSQL sql.NullString
			if scanErr := idxRows.Scan(&idxSQL); scanErr == nil {
				sIdx := strings.TrimSpace(idxSQL.String)
				if sIdx != "" {
					if !strings.HasSuffix(sIdx, ";") {
						sIdx += ";"
					}
					idxDDLs = append(idxDDLs, sIdx)
				}
			}
		}
		if len(idxDDLs) > 0 {
			ddl += "\n" + strings.Join(idxDDLs, "\n")
		}
	}
	return ddl, nil
}

func (s *SQLiteSession) GetTableEstimate(ctx context.Context, tableName string) (*driver.TableEstimate, error) {
	var count int64
	// Fast count for safety guard
	query := fmt.Sprintf("SELECT COUNT(*) FROM %s", quoteIdentifier(tableName))
	if err := s.db.QueryRowContext(ctx, query).Scan(&count); err != nil {
		return &driver.TableEstimate{RowCount: 0, SizeBytes: 0}, nil
	}
	return &driver.TableEstimate{
		RowCount:  count,
		SizeBytes: count * 128, // Approximation
	}, nil
}

func (s *SQLiteSession) Explain(ctx context.Context, querySQL string) (*driver.ExplainPlan, error) {
	if strings.TrimSpace(querySQL) == "" {
		return &driver.ExplainPlan{Rows: []driver.ExplainRow{}}, nil
	}
	cleanedSQL, err := driver.ExplainTarget(driver.SplitSQLStatements(querySQL, "sqlite"))
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+cleanedSQL)
	if err != nil {
		var se *sqlite.Error
		if errors.As(err, &se) {
			switch se.Code() {
			case 1, 21, 23, 25: // SQLITE_ERROR, SQLITE_MISUSE, SQLITE_AUTH, SQLITE_RANGE
				return nil, fmt.Errorf("%w: %w", driver.ErrInvalidQuery, err)
			}
		}
		return nil, err
	}
	defer rows.Close()

	planRows, err := driver.ScanExplainRows(rows)
	if err != nil {
		return nil, err
	}

	return &driver.ExplainPlan{
		Rows: planRows,
	}, nil
}

func (s *SQLiteSession) CancelQuery(ctx context.Context, queryID string) error {
	all := queryID == "" || queryID == "active"
	s.mu.Lock()
	var toCancel []context.CancelFunc
	if all {
		for _, c := range s.queries {
			if c != nil {
				toCancel = append(toCancel, c)
			}
		}
	} else if c, ok := s.queries[queryID]; ok && c != nil {
		toCancel = append(toCancel, c)
	} else {
		for k, c := range s.queries {
			if strings.HasPrefix(k, queryID+"#") && c != nil {
				toCancel = append(toCancel, c)
			}
		}
	}
	s.mu.Unlock()

	for _, c := range toCancel {
		c()
	}
	return nil
}

func (s *SQLiteSession) GetProcesslist(ctx context.Context) (*driver.ProcesslistResult, error) {
	// ponytail: SQLite is an embedded single-process engine without multi-client thread visibility.
	return &driver.ProcesslistResult{
		CurrentThreadID: 1,
		Threads: []driver.ProcessItem{
			{
				ID:      1,
				User:    "local",
				Host:    "localhost",
				DB:      "main",
				Command: "Embedded",
				Time:    0,
				State:   "idle",
				Info:    "SQLite embedded connection",
			},
		},
		Locks: []driver.LockWait{},
	}, nil
}

func (s *SQLiteSession) KillProcess(ctx context.Context, threadID int64, killConnection bool) error {
	// ponytail: No-op for SQLite embedded database
	return nil
}

// GetDatabaseDiagnostics returns physical storage and metadata for SQLite.
func (s *SQLiteSession) GetDatabaseDiagnostics(ctx context.Context) ([]driver.DatabaseDiagnostics, error) {
	var pageSize, pageCount, freelistCount int64
	_ = s.db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize)
	_ = s.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount)
	_ = s.db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freelistCount)

	totalSize := pageCount * pageSize
	freeSize := freelistCount * pageSize

	schema, _ := s.InspectSchema(ctx, "main")
	tableCount := int64(0)
	if schema != nil {
		tableCount = int64(len(schema.Tables))
	}

	name := "main"
	if s.dsn != "" {
		name = filepath.Base(s.dsn)
	}

	return []driver.DatabaseDiagnostics{
		{
			Name:         name,
			TableCount:   tableCount,
			DataSize:     totalSize - freeSize,
			IndexSize:    0,
			OverheadSize: freeSize,
			TotalSize:    totalSize,
			Charset:      "UTF-8",
			Collation:    "BINARY",
			IsSystem:     false,
		},
	}, nil
}

func (s *SQLiteSession) GetTableDiagnostics(ctx context.Context, database, table string) ([]driver.TableDiagnostics, error) {
	var pageSize, freelistCount int64
	_ = s.db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize)
	_ = s.db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freelistCount)

	freeSize := freelistCount * pageSize

	schema, err := s.InspectSchema(ctx, "main")
	if err != nil {
		return nil, err
	}

	// SQLite has no per-table storage counters: derive each table's footprint
	// from dbstat (when available) and split it into data vs index bytes.
	perTable := map[string][2]int64{} // name -> {data, index}
	var dbstatErr error
	statRows, err := s.db.QueryContext(ctx,
		`SELECT name, SUM(pgsize) FROM dbstat WHERE aggregate = 1 GROUP BY name`)
	if err != nil {
		dbstatErr = err
	} else {
		for statRows.Next() {
			var name string
			var size int64
			if err := statRows.Scan(&name, &size); err != nil {
				dbstatErr = err
				break
			}
			perTable[name] = [2]int64{size, 0}
		}
		if err := statRows.Err(); err != nil {
			dbstatErr = err
		}
		// Close before opening the next query to prevent pool=1 deadlock on :memory: databases.
		statRows.Close()
	}

	// Re-attribute entries that belong to indexes of a known table.
	// Note: SQLite's dbstat virtual table has (name, pgsize) — join sqlite_master to get tbl_name.
	if dbstatErr == nil {
		idxRows, qerr := s.db.QueryContext(ctx,
			`SELECT d.name, m.tbl_name, SUM(d.pgsize) FROM dbstat d JOIN sqlite_master m ON m.name = d.name AND m.type = 'index' WHERE d.aggregate = 1 GROUP BY d.name, m.tbl_name`)
		if qerr == nil {
			for idxRows.Next() {
				var idxName, tblName string
				var size int64
				if err := idxRows.Scan(&idxName, &tblName, &size); err != nil {
					break
				}
				if cur, ok := perTable[tblName]; ok {
					perTable[tblName] = [2]int64{cur[0], cur[1] + size}
				}
				delete(perTable, idxName)
			}
			idxRows.Close()
		}
	}

	var results []driver.TableDiagnostics
	for _, tbl := range schema.Tables {
		if table != "" && !strings.EqualFold(tbl.Name, table) {
			continue
		}
		var rowCount int64
		_ = s.db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", quoteIdentifier(tbl.Name))).Scan(&rowCount)

		hasPk := false
		for _, col := range tbl.Columns {
			if col.IsPrimaryKey {
				hasPk = true
				break
			}
		}

		var dataSize, indexSize int64
		if sizes, ok := perTable[tbl.Name]; ok && dbstatErr == nil {
			dataSize, indexSize = sizes[0], sizes[1]
		}

		results = append(results, driver.TableDiagnostics{
			Name:          tbl.Name,
			Engine:        "SQLite",
			Rows:          rowCount,
			DataSize:      dataSize,
			IndexSize:     indexSize,
			OverheadSize:  freeSize,
			RowFormat:     "Dynamic",
			Collation:     "BINARY",
			HasPrimaryKey: hasPk,
		})
	}
	if results == nil {
		results = []driver.TableDiagnostics{}
	}
	return results, nil
}

func (s *SQLiteSession) ExecuteMaintenance(ctx context.Context, database string, tables []string, action string) ([]driver.MaintenanceResult, error) {
	upperAction := strings.ToUpper(strings.TrimSpace(action))
	var results []driver.MaintenanceResult

	switch upperAction {
	case "OPTIMIZE", "VACUUM":
		_, err := s.db.ExecContext(ctx, "VACUUM")
		status := "OK"
		msg := "Database vacuumed successfully"
		if err != nil {
			status = "Error"
			msg = err.Error()
		}
		results = append(results, driver.MaintenanceResult{
			Table:   "database",
			Op:      "VACUUM",
			Status:  status,
			Message: msg,
		})
	case "ANALYZE":
		_, err := s.db.ExecContext(ctx, "ANALYZE")
		status := "OK"
		msg := "Statistics gathered successfully"
		if err != nil {
			status = "Error"
			msg = err.Error()
		}
		results = append(results, driver.MaintenanceResult{
			Table:   "database",
			Op:      "ANALYZE",
			Status:  status,
			Message: msg,
		})
	case "CHECK", "INTEGRITY_CHECK":
		var checkRes string
		err := s.db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&checkRes)
		status := "OK"
		if err != nil {
			status = "Error"
			checkRes = err.Error()
		}
		results = append(results, driver.MaintenanceResult{
			Table:   "database",
			Op:      "INTEGRITY_CHECK",
			Status:  status,
			Message: checkRes,
		})
	default:
		return nil, fmt.Errorf("unsupported SQLite maintenance action: %s", action)
	}

	return results, nil
}

func (s *SQLiteSession) GetRedundantIndexes(ctx context.Context, database, table string) ([]driver.RedundantIndex, error) {
	schema, err := s.InspectSchema(ctx, "main")
	if err != nil {
		return nil, err
	}
	var tables []driver.TableMetadata
	if table != "" {
		for _, tbl := range schema.Tables {
			if strings.EqualFold(tbl.Name, table) {
				tables = append(tables, tbl)
			}
		}
	} else {
		tables = schema.Tables
	}
	return driver.DetectRedundantIndexes("sqlite", "main", tables), nil
}

func (s *SQLiteSession) PeekForeignKeyRow(ctx context.Context, database, table, column string, value any) (*driver.PeekResult, error) {
	sqlCmd := fmt.Sprintf("SELECT * FROM %s WHERE %s = ? LIMIT 1", quoteIdentifier(table), quoteIdentifier(column))
	rows, err := s.db.QueryContext(ctx, sqlCmd, value)
	if err != nil {
		return nil, fmt.Errorf("failed to peek foreign key row: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	if !rows.Next() {
		return &driver.PeekResult{
			Table:   table,
			KeyCol:  column,
			KeyVal:  value,
			Row:     nil,
			Columns: cols,
		}, nil
	}

	rawVals := make([]any, len(cols))
	scanArgs := make([]any, len(cols))
	for i := range rawVals {
		scanArgs[i] = &rawVals[i]
	}

	if err := rows.Scan(scanArgs...); err != nil {
		return nil, err
	}

	rowMap := make(map[string]any, len(cols))
	for i, col := range cols {
		rowMap[col] = driver.FormatValueForJSON(rawVals[i])
	}

	return &driver.PeekResult{
		Table:   table,
		KeyCol:  column,
		KeyVal:  value,
		Row:     rowMap,
		Columns: cols,
	}, nil
}

func (s *SQLiteSession) InspectTableLocks(ctx context.Context, database, table string) ([]driver.TableLockInfo, error) {
	// In-process SQLite does not maintain an external metadata lock wait table.
	return []driver.TableLockInfo{}, nil
}

func (s *SQLiteSession) ExecSafeDDL(ctx context.Context, ddl string, lockTimeoutSec int) (*driver.ExecResult, error) {
	if lockTimeoutSec <= 0 {
		lockTimeoutSec = 3
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to obtain dedicated sqlite connection: %w", err)
	}
	defer conn.Close()

	_, _ = conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", lockTimeoutSec*1000))
	defer func() {
		_, _ = conn.ExecContext(context.Background(), "PRAGMA busy_timeout = 5000;")
	}()

	start := time.Now()
	res, err := conn.ExecContext(ctx, ddl)
	duration := time.Since(start).Milliseconds()
	if err != nil {
		return nil, err
	}

	rowsAff, _ := res.RowsAffected()
	lastID, _ := res.LastInsertId()
	return &driver.ExecResult{
		RowsAffected: rowsAff,
		LastInsertID: lastID,
		ExecutionMs:  duration,
		Message:      "Safe DDL executed successfully on SQLite",
	}, nil
}

func (s *SQLiteSession) InspectClusterHealth(ctx context.Context) (*driver.ClusterHealthReport, error) {
	return &driver.ClusterHealthReport{
		TopologyType:        "standalone",
		ClusterName:         "standalone-sqlite",
		ClusterStatus:       "Standalone File Engine",
		ClusterSize:         1,
		LocalNodeName:       "local",
		LocalNodeState:      "Active",
		BottleneckDiagnosis: "SQLite embedded standalone engine (clustering not applicable)",
		BottleneckSeverity:  "ok",
		Nodes: []driver.ClusterNodeInfo{
			{
				Name:    "local",
				Address: s.dsn,
				State:   "Active",
				IsLocal: true,
				Status:  "online",
			},
		},
	}, nil
}

func (s *SQLiteSession) SampleFlightMetrics(ctx context.Context) (*driver.FlightMetricSample, error) {
	return &driver.FlightMetricSample{
		SampledAt:          time.Now(),
		Questions:          s.queryCount.Load(),
		ThreadsRunning:     1,
		ThreadsConnected:   1,
		RowLockWaits:       0,
		BufferPoolWaitFree: 0,
		ActiveQueries:      []driver.FlightQueryInfo{},
	}, nil
}

func (s *SQLiteSession) Close() error {
	return s.db.Close()
}

func (s *SQLiteSession) ExecRaw(ctx context.Context, sql string, args ...any) (int64, error) {
	s.queryCount.Add(1)
	res, err := s.db.ExecContext(ctx, sql, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (s *SQLiteSession) QueryRaw(ctx context.Context, sql string, args ...any) ([][]any, error) {
	rows, err := s.db.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var result [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		result = append(result, vals)
	}
	return result, rows.Err()
}

// InspectServerVariables introspects SQLite configuration pragmas.
func (s *SQLiteSession) InspectServerVariables(ctx context.Context) (*driver.ServerVariablesReport, error) {
	pragmas := []struct {
		name, desc, category string
	}{
		{"journal_mode", "Controls write-ahead logging (WAL) vs rollback journal.", "IO & Durability"},
		{"synchronous", "Controls disk sync durability (FULL, NORMAL, OFF).", "IO & Durability"},
		{"cache_size", "Number of database disk pages held in memory cache.", "Memory & Buffer"},
		{"temp_store", "Location of temporary tables and indices (MEMORY vs FILE).", "Memory & Buffer"},
		{"foreign_keys", "Enforcement of foreign key constraints.", "General"},
		{"busy_timeout", "Milliseconds to sleep and retry when database is locked.", "Concurrency & Lock"},
		{"wal_autocheckpoint", "Number of WAL pages before auto-checkpoint to DB.", "IO & Durability"},
	}

	var vars []driver.ServerVariable
	for _, p := range pragmas {
		var val string
		_ = s.db.QueryRowContext(ctx, fmt.Sprintf("PRAGMA %s", p.name)).Scan(&val)
		vars = append(vars, driver.ServerVariable{
			Name:             p.name,
			Value:            val,
			Scope:            "Global",
			IsDynamic:        true,
			Category:         p.category,
			Description:      p.desc,
			Severity:         "info",
			IsCurated:        false,
			MyCnfSnippet:     fmt.Sprintf("PRAGMA %s = %s;", p.name, val),
			SetGlobalSnippet: fmt.Sprintf("PRAGMA %s = %s;", p.name, val),
		})
	}

	var version string
	_ = s.db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version)

	return &driver.ServerVariablesReport{
		Engine:       "sqlite",
		Version:      version,
		TotalCount:   len(vars),
		CuratedCount: 0,
		Variables:    vars,
	}, nil
}

// ExecScriptConn pins a single physical SQLite connection for a multi-statement script
// so PRAGMA foreign_keys and BEGIN/COMMIT blocks execute on the same connection.
func (s *SQLiteSession) ExecScriptConn(ctx context.Context, fn func(exec func(context.Context, string) (*driver.ExecResult, error)) error) error {
	type execer interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}
	execWith := func(ex execer) func(context.Context, string) (*driver.ExecResult, error) {
		return func(c context.Context, q string) (*driver.ExecResult, error) {
			start := time.Now()
			res, err := ex.ExecContext(c, q)
			if err != nil {
				return nil, err
			}
			rowsAff, _ := res.RowsAffected()
			lastID, _ := res.LastInsertId()
			return &driver.ExecResult{
				RowsAffected: rowsAff,
				LastInsertID: lastID,
				ExecutionMs:  time.Since(start).Milliseconds(),
				Message:      fmt.Sprintf("Query OK, %d rows affected", rowsAff),
			}, nil
		}
	}
	restore := func(ex execer) {
		restoreCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = ex.ExecContext(restoreCtx, "ROLLBACK")
		_, _ = ex.ExecContext(restoreCtx, "PRAGMA foreign_keys = ON;")
		cancel()
	}

	// ponytail: a one-connection pool already keeps script state on the same physical
	// connection; pinning it starves nested reads such as the pre-DDL backup.
	if s.singleConn {
		defer restore(s.db)
		return fn(execWith(s.db))
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() {
		restore(conn)
		_ = conn.Close()
	}()
	return fn(execWith(conn))
}

// QueryStreamReadOnly enforces SQLite engine-level PRAGMA query_only = ON on a pinned connection.
func (s *SQLiteSession) QueryStreamReadOnly(ctx context.Context, sqlStr string, limit int) (driver.RowStream, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA query_only = ON;"); err != nil {
		_ = conn.Close()
		return nil, err
	}
	restore := func() {
		restoreCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = conn.ExecContext(restoreCtx, "PRAGMA query_only = OFF;")
		cancel()
		_ = conn.Close()
	}
	querySQL := driver.ApplyLimitClause(sqlStr, limit)
	rows, err := conn.QueryContext(ctx, querySQL)
	if err != nil {
		restore()
		return nil, err
	}
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		_ = rows.Close()
		restore()
		return nil, err
	}
	return driver.NewSQLRowStream(rows, driver.ColumnsFromTypes(colTypes), restore), nil
}

func isMemoryDSN(dsn string) bool {
	return strings.Contains(dsn, ":memory:") || strings.Contains(dsn, "mode=memory")
}

func quoteIdentifier(id string) string {
	return driver.QuoteIdentifier(id, "sqlite")
}
