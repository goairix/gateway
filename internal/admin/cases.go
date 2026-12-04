package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	clientv3 "go.etcd.io/etcd/client/v3"
)

type regressionCase struct {
	Name     string      `json:"name"`
	Path     string      `json:"path"`
	Expected trialResult `json:"expected"`
}

type caseCatalog struct {
	Cases    []regressionCase `json:"cases"`
	Revision string           `json:"revision"`
}

func (s *Store) caseKey() string { return s.key + "/admin/cases" }

func (s *Store) caseCatalog(ctx context.Context) (caseCatalog, error) {
	catalog := caseCatalog{Cases: []regressionCase{}, Revision: "0"}
	if s.client == nil {
		return catalog, nil
	}
	result, err := s.client.Get(ctx, s.caseKey())
	if err != nil {
		return catalog, err
	}
	if len(result.Kvs) > 0 {
		kv := result.Kvs[0]
		catalog.Revision = strconv.FormatInt(kv.ModRevision, 10)
		err = json.Unmarshal(kv.Value, &catalog.Cases)
	}
	return catalog, err
}

func (c Console) listCases(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	catalog, err := c.Store.caseCatalog(ctx)
	if err != nil {
		fail(w, 503, "读取回归用例失败")
		return
	}
	respond(w, 200, catalog)
}

type caseChange struct {
	Name     string `json:"name"`
	Revision string `json:"revision"`
	Path     string `json:"path"`
	Version  string `json:"version"`
}

func (c Console) saveCase(w http.ResponseWriter, r *http.Request)   { c.changeCases(w, r, true) }
func (c Console) deleteCase(w http.ResponseWriter, r *http.Request) { c.changeCases(w, r, false) }

func (c Console) changeCases(w http.ResponseWriter, r *http.Request, save bool) {
	if c.Store.client == nil {
		fail(w, 403, "静态配置只读")
		return
	}
	var cmd caseChange
	if !readJSON(w, r, &cmd) {
		return
	}
	cmd.Name = strings.TrimSpace(cmd.Name)
	if cmd.Name == "" || utf8.RuneCountInString(cmd.Name) > 80 || strings.IndexFunc(cmd.Name, unicode.IsControl) >= 0 {
		fail(w, 400, "用例名称须为 1 至 80 个可显示字符")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	catalog, err := c.Store.caseCatalog(ctx)
	if err != nil {
		fail(w, 503, "读取回归用例失败")
		return
	}
	if catalog.Revision != cmd.Revision {
		fail(w, 409, "用例已变化，请刷新用例")
		return
	}
	rev, _ := strconv.ParseInt(catalog.Revision, 10, 64)
	checks := []clientv3.Cmp{clientv3.Compare(clientv3.ModRevision(c.Store.caseKey()), "=", rev)}
	index := slices.IndexFunc(catalog.Cases, func(item regressionCase) bool { return item.Name == cmd.Name })
	if save {
		if index >= 0 {
			fail(w, 409, "用例名称已存在")
			return
		}
		if len(catalog.Cases) >= 100 || len(cmd.Path) > 2048 {
			fail(w, 400, "最多保存 100 条用例，每条路径最多 2048 字节")
			return
		}
		u, err := trialURL(cmd.Path)
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		current, _ := c.trialMatchers(ctx, w, cmd.Version, nil)
		if current == nil {
			return
		}
		checks = append(checks, clientv3.Compare(clientv3.ModRevision(c.Store.key), "=", current.revision))
		catalog.Cases = append(catalog.Cases, regressionCase{cmd.Name, cmd.Path, current.matchTrial(*u)})
	} else {
		if index < 0 {
			fail(w, 404, "用例不存在")
			return
		}
		catalog.Cases = slices.Delete(catalog.Cases, index, index+1)
	}
	data, err := json.Marshal(catalog.Cases)
	if err != nil || len(data) > 768<<10 {
		fail(w, 400, "用例集合过大")
		return
	}
	res, err := c.Store.client.Txn(ctx).If(checks...).Then(clientv3.OpPut(c.Store.caseKey(), string(data))).Commit()
	if err != nil {
		fail(w, 503, "写入结果待确认，请刷新用例")
		return
	}
	if !res.Succeeded {
		fail(w, 409, "配置或用例已变化，请刷新")
		return
	}
	respond(w, 200, map[string]bool{"ok": true})
}

type caseDifference struct {
	regressionCase
	Current trialResult  `json:"current"`
	Draft   *trialResult `json:"draft,omitempty"`
	Status  string       `json:"status"`
}

func compareCases(items []regressionCase, current, draft *trialMatcher) ([]caseDifference, error) {
	differences := []caseDifference{}
	for _, item := range items {
		u, err := trialURL(item.Path)
		if err != nil {
			return nil, errors.New("回归用例包含无效路径")
		}
		actual := current.matchTrial(*u)
		diff := caseDifference{regressionCase: item, Current: actual, Status: "drift"}
		matches := reflect.DeepEqual(item.Expected, actual)
		if draft != nil {
			candidate := draft.matchTrial(*u)
			if reflect.DeepEqual(candidate, actual) {
				continue
			}
			diff.Draft = &candidate
			switch {
			case matches:
				diff.Status = "introduced"
			case reflect.DeepEqual(candidate, item.Expected):
				diff.Status = "fixed"
			default:
				diff.Status = "changed"
			}
		} else if matches {
			continue
		}
		differences = append(differences, diff)
	}
	return differences, nil
}

func (c Console) runCases(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string           `json:"version"`
		Draft   *routeDraft      `json:"draft"`
		Cases   []regressionCase `json:"cases"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	items := req.Cases
	if c.Store.client != nil {
		if items != nil {
			fail(w, 400, "当前环境使用共享用例")
			return
		}
		catalog, err := c.Store.caseCatalog(ctx)
		if err != nil {
			fail(w, 503, "读取回归用例失败")
			return
		}
		items = catalog.Cases
	}
	current, draft := c.trialMatchers(ctx, w, req.Version, req.Draft)
	if current == nil {
		return
	}
	diff, err := compareCases(items, current, draft)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	respond(w, 200, map[string]any{"total": len(items), "differences": diff})
}
