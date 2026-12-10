// Package h3refund 按一份显式的单号清单，把没有任务号、未结算的 H3 预留整笔退回。
// 它只处理清单里的单号，不按条件扫描；每一笔的判断与写入都交给网关自己的结算事务。
package h3refund

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Entry 是清单里的一行：这笔预留在清单制作时的样子，也是执行前要在锁内逐项核对的条件。
type Entry struct {
	Line       int // 清单里的行号（含表头，从 1 起），出错时指给人看
	CreatedAt  string
	RequestID  string
	UserID     int64
	APIKeyID   int64
	AccountID  int64
	Resolution string
	Seconds    int
	Credits    float64
	OrgQuota   bool
}

// utf8BOM 是 Excel 另存为 CSV 时可能带上的字节序标记。
var utf8BOM = string(rune(0xFEFF))

var requiredColumns = []string{"request_id", "user_id", "api_key_id", "account_id", "seconds", "credits", "org_quota_reserved"}

// ParseList 严格解析清单：缺列、空单号、重复单号、非正数、无法识别的布尔值都直接拒绝，不猜。
func ParseList(r io.Reader) ([]Entry, error) {
	reader := csv.NewReader(r)
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = true
	header, err := reader.Read()
	if errors.Is(err, io.EOF) {
		return nil, errors.New("清单为空")
	}
	if err != nil {
		return nil, fmt.Errorf("读取清单表头: %w", err)
	}
	col := make(map[string]int, len(header))
	for i, name := range header {
		name = strings.TrimPrefix(strings.TrimSpace(name), utf8BOM)
		if _, dup := col[name]; dup {
			return nil, fmt.Errorf("清单表头重复列 %q", name)
		}
		col[name] = i
	}
	for _, name := range requiredColumns {
		if _, ok := col[name]; !ok {
			return nil, fmt.Errorf("清单缺少列 %q", name)
		}
	}
	var entries []Entry
	seen := map[string]int{}
	for line := 2; ; line++ {
		rec, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("清单第 %d 行: %w", line, err)
		}
		if len(rec) != len(header) {
			return nil, fmt.Errorf("清单第 %d 行有 %d 列，表头有 %d 列", line, len(rec), len(header))
		}
		get := func(name string) string { return strings.TrimSpace(rec[col[name]]) }
		e := Entry{Line: line, RequestID: get("request_id")}
		if i, ok := col["created_beijing"]; ok {
			e.CreatedAt = strings.TrimSpace(rec[i])
		}
		if i, ok := col["resolution"]; ok {
			e.Resolution = strings.TrimSpace(rec[i])
		}
		if e.RequestID == "" || strings.ContainsAny(e.RequestID, " \t\r\n") || len(e.RequestID) > 180 {
			return nil, fmt.Errorf("清单第 %d 行单号为空、含空白或超过 180 字符", line)
		}
		if first, dup := seen[e.RequestID]; dup {
			return nil, fmt.Errorf("清单第 %d 行单号与第 %d 行重复", line, first)
		}
		seen[e.RequestID] = line
		for _, f := range []struct {
			name string
			dst  *int64
		}{{"user_id", &e.UserID}, {"api_key_id", &e.APIKeyID}, {"account_id", &e.AccountID}} {
			v, perr := strconv.ParseInt(get(f.name), 10, 64)
			if perr != nil || v <= 0 {
				return nil, fmt.Errorf("清单第 %d 行 %s 不是正整数: %q", line, f.name, get(f.name))
			}
			*f.dst = v
		}
		seconds, perr := strconv.Atoi(get("seconds"))
		if perr != nil || seconds <= 0 {
			return nil, fmt.Errorf("清单第 %d 行 seconds 不是正整数: %q", line, get("seconds"))
		}
		e.Seconds = seconds
		credits, perr := strconv.ParseFloat(get("credits"), 64)
		if perr != nil || credits <= 0 {
			return nil, fmt.Errorf("清单第 %d 行 credits 不是正数: %q", line, get("credits"))
		}
		e.Credits = credits
		switch strings.ToLower(get("org_quota_reserved")) {
		case "t", "true":
			e.OrgQuota = true
		case "f", "false":
			e.OrgQuota = false
		default:
			return nil, fmt.Errorf("清单第 %d 行 org_quota_reserved 只能是 t 或 f: %q", line, get("org_quota_reserved"))
		}
		entries = append(entries, e)
	}
	if len(entries) == 0 {
		return nil, errors.New("清单没有任何单号")
	}
	return entries, nil
}
