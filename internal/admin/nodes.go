package admin

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/server"
)

type Node struct{ Name, URL string }

func ParseNodes(value string) ([]Node, error) {
	var nodes []Node
	seenNames, seenURLs := map[string]bool{}, map[string]bool{}
	for entry := range strings.SplitSeq(value, ",") {
		name, address, ok := strings.Cut(strings.TrimSpace(entry), "=")
		u, err := url.Parse(address)
		if !ok || name == "" || err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return nil, fmt.Errorf("节点应为 名称=http(s)://主机:端口")
		}
		u.Path = "/routes/status"
		if seenNames[name] || seenURLs[u.String()] {
			return nil, fmt.Errorf("节点名称或地址重复: %s", name)
		}
		nodes = append(nodes, Node{name, u.String()})
		seenNames[name], seenURLs[u.String()] = true, true
	}
	return nodes, nil
}

type nodeState struct {
	Name  string `json:"name"`
	State string `json:"state"`
	*server.RouteStatus
}

var nodeClient = &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (c Console) pollNodes(ctx context.Context, digest string) []nodeState {
	states := make([]nodeState, len(c.Nodes))
	var group sync.WaitGroup
	for i, node := range c.Nodes {
		group.Go(func() {
			states[i] = nodeState{Name: node.Name, State: "unreachable"}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, node.URL, nil)
			if err != nil {
				return
			}
			req.Header.Set("Authorization", "Bearer "+c.Token)
			resp, err := nodeClient.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return
			}
			var status server.RouteStatus
			if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&status) != nil || status.AppliedAt.IsZero() {
				return
			}
			sum, err := hex.DecodeString(status.Digest)
			if err != nil || len(sum) != 32 {
				return
			}
			states[i].RouteStatus = &status
			states[i].State = "pending"
			if status.Digest == digest {
				states[i].State = "applied"
			}
		})
	}
	group.Wait()
	return states
}
