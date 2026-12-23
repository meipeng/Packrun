package dbconsole

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ErrNoStatements 输入中没有可执行的 SQL 语句（仅空白、分号或注释）。
var ErrNoStatements = errors.New("没有可执行的 SQL 语句")

// maxBatchConcurrency 单次批量执行的最大并发连接数，避免大量语句瞬间占满数据库连接。
const maxBatchConcurrency = 8

// 批量执行模式：parallel 每条语句独立连接并行执行；sequential 同一连接按输入顺序执行。
const (
	ModeParallel   = "parallel"
	ModeSequential = "sequential"
)

// BatchStatementResult 批量执行中单条 SQL 的执行结果。
type BatchStatementResult struct {
	SQL           string       `json:"sql"`
	Status        string       `json:"status"` // success | error
	StatementType string       `json:"statementType"`
	Result        *QueryResult `json:"result,omitempty"`
	Error         string       `json:"error,omitempty"`
	ElapsedMs     int64        `json:"elapsedMs"`
}

// BatchQueryResult 一次提交多条 SQL 的汇总结果，Statements 严格按输入顺序排列。
type BatchQueryResult struct {
	Statements []BatchStatementResult `json:"statements"`
	Total      int                    `json:"total"`
	Succeeded  int                    `json:"succeeded"`
	Failed     int                    `json:"failed"`
	ElapsedMs  int64                  `json:"elapsedMs"`
	Mode       string                 `json:"mode"`
}

// SplitStatements 以分号作为语句结束符拆分多条 SQL（按 MySQL 语法解析）：
// 正确忽略字符串、反引号标识符与注释中的分号，并丢弃空语句及仅含注释的语句。
func SplitStatements(sqlText string) ([]string, error) {
	return splitStatements(DialectMySQL, sqlText)
}

// splitStatements 按指定数据库类型拆分多条 SQL：忽略字符串/标识符、PostgreSQL 美元引号与注释中的分号。
func splitStatements(d Dialect, sqlText string) ([]string, error) {
	d = NormalizeDialect(string(d))
	stmts := make([]string, 0)
	var b strings.Builder
	hasContent := false
	n := len(sqlText)
	i := 0

	flush := func() {
		if hasContent {
			if s := strings.TrimSpace(b.String()); s != "" {
				stmts = append(stmts, s)
			}
		}
		b.Reset()
		hasContent = false
	}

	for i < n {
		c := sqlText[i]

		if c == '\'' || c == '"' || c == '`' || (d == DialectSQLServer && c == '[') {
			end, err := scanQuotedSection(sqlText, i, d)
			if err != nil {
				return nil, err
			}
			b.WriteString(sqlText[i:end])
			hasContent = true
			i = end
			continue
		}

		if d == DialectPostgres && c == '$' {
			if end, _, okTag := matchDollarSection(sqlText, i); okTag {
				b.WriteString(sqlText[i:end])
				hasContent = true
				i = end
				continue
			} else if _, isTag := dollarTagAt(sqlText, i); isTag {
				return nil, errors.New("SQL 美元引号未闭合")
			}
		}

		if c == '-' && i+1 < n && sqlText[i+1] == '-' &&
			(d != DialectMySQL || i+2 >= n || isSpace(sqlText[i+2])) {
			start := i
			for i < n && sqlText[i] != '\n' {
				i++
			}
			b.WriteString(sqlText[start:i])
			continue
		}
		if d == DialectMySQL && c == '#' {
			start := i
			for i < n && sqlText[i] != '\n' {
				i++
			}
			b.WriteString(sqlText[start:i])
			continue
		}
		if c == '/' && i+1 < n && sqlText[i+1] == '*' {
			end := strings.Index(sqlText[i+2:], "*/")
			if end < 0 {
				return nil, errors.New("SQL 块注释未闭合")
			}
			stop := i + 2 + end + 2
			b.WriteString(sqlText[i:stop])
			i = stop
			continue
		}

		if c == ';' {
			flush()
			i++
			continue
		}
		if !isSpace(c) {
			hasContent = true
		}
		b.WriteByte(c)
		i++
	}
	flush()
	return stmts, nil
}

type statementRunner func(ctx context.Context, stmt string) (*QueryResult, error)

// formatBatchError 把执行错误归一化为面向用户的中文提示（按数据库方言分类常见错误）。
func formatBatchError(d Dialect, err error) string {
	if err == nil {
		return ""
	}
	msg := FormatError(d, err)
	switch msg {
	case "已取消执行", "执行超时":
		return msg
	}
	return "SQL 执行失败: " + msg
}

// runStatementsParallel 并行执行全部语句，结果按下标写回以严格保持输入顺序。
func runStatementsParallel(ctx context.Context, d Dialect, stmts []string, run statementRunner) []BatchStatementResult {
	out := make([]BatchStatementResult, len(stmts))
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxBatchConcurrency)
	for i, stmt := range stmts {
		wg.Add(1)
		go func(idx int, sqlText string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			start := time.Now()
			res, err := run(ctx, sqlText)
			elapsed := time.Since(start).Milliseconds()
			if err != nil {
				out[idx] = BatchStatementResult{
					SQL:       sqlText,
					Status:    "error",
					Error:     formatBatchError(d, err),
					ElapsedMs: elapsed,
				}
				return
			}
			out[idx] = BatchStatementResult{
				SQL:           sqlText,
				Status:        "success",
				StatementType: res.StatementType,
				Result:        res,
				ElapsedMs:     elapsed,
			}
		}(i, stmt)
	}
	wg.Wait()
	return out
}

// runStatementsSequential 在同一连接上按输入顺序逐条执行语句，
// 支持 BEGIN/COMMIT、会话变量、临时表等依赖同一会话的用法。
func runStatementsSequential(ctx context.Context, cfg ConnConfig, defaultDB string, stmts []string, limit int) []BatchStatementResult {
	out := make([]BatchStatementResult, len(stmts))
	failAll := func(msg string) []BatchStatementResult {
		for i, stmt := range stmts {
			out[i] = BatchStatementResult{SQL: stmt, Status: "error", Error: msg}
		}
		return out
	}
	d := cfg.dialect()
	db, err := Open(cfg)
	if err != nil {
		return failAll("SQL 执行失败: " + FormatError(d, err))
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return failAll(formatBatchError(d, err))
	}
	defer conn.Close()

	for i, stmt := range stmts {
		if ctx.Err() != nil {
			out[i] = BatchStatementResult{SQL: stmt, Status: "error", Error: formatBatchError(d, ctx.Err())}
			continue
		}
		start := time.Now()
		res, err := runOnQueryer(ctx, d, conn, stmt, limit)
		if err != nil {
			out[i] = BatchStatementResult{
				SQL:       stmt,
				Status:    "error",
				Error:     formatBatchError(d, err),
				ElapsedMs: time.Since(start).Milliseconds(),
			}
			continue
		}
		resolveEditableOn(ctx, conn, cfg, defaultDB, stmt, res)
		out[i] = BatchStatementResult{
			SQL:           stmt,
			Status:        "success",
			StatementType: res.StatementType,
			Result:        res,
			ElapsedMs:     time.Since(start).Milliseconds(),
		}
	}
	return out
}

// RunBatch 拆分并执行多条 SQL。mode 为空或 parallel 时每条语句独立连接并行执行；
// sequential 时在同一连接上按输入顺序执行（支持事务/会话变量/临时表）。
// 单条语句失败不影响其它语句，每条语句的状态、结果与错误信息按输入顺序返回。
func RunBatch(ctx context.Context, cfg ConnConfig, defaultDB, sqlText string, limit int, mode string) (*BatchQueryResult, error) {
	if mode == "" {
		mode = ModeParallel
	}
	if mode != ModeParallel && mode != ModeSequential {
		return nil, fmt.Errorf("未知执行模式：%s", mode)
	}
	stmts, err := splitStatements(cfg.dialect(), sqlText)
	if err != nil {
		return nil, err
	}
	if len(stmts) == 0 {
		return nil, ErrNoStatements
	}
	start := time.Now()
	var results []BatchStatementResult
	if mode == ModeSequential {
		results = runStatementsSequential(ctx, cfg, defaultDB, stmts, limit)
	} else {
		results = runStatementsParallel(ctx, cfg.dialect(), stmts, func(ctx context.Context, stmt string) (*QueryResult, error) {
			res, err := Run(ctx, cfg, stmt, limit)
			if err != nil {
				return nil, err
			}
			ResolveEditable(ctx, cfg, defaultDB, stmt, res)
			return res, nil
		})
	}

	batch := &BatchQueryResult{
		Statements: results,
		Total:      len(results),
		Mode:       mode,
	}
	for _, item := range results {
		if item.Status == "success" {
			batch.Succeeded++
		} else {
			batch.Failed++
		}
	}
	batch.ElapsedMs = time.Since(start).Milliseconds()
	return batch, nil
}
