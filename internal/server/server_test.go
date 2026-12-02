package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ldmapi/internal/relay"
	"ldmapi/internal/store"
	"ldmapi/internal/upstream"
)

func intp(v int) *int { return &v }

func boolp(v bool) *bool { return &v }

func TestPasswordHashAndVerify(t *testing.T) {
	salt := randomHex(16)
	h1 := hashPassword("hunter2", salt)
	h2 := hashPassword("hunter2", salt)
	if h1 != h2 {
		t.Error("相同密码与盐应得到相同摘要")
	}
	if h1 == hashPassword("hunter3", salt) {
		t.Error("不同密码不应得到相同摘要")
	}
	if len(h1) != 64 {
		t.Errorf("SHA-256 摘要应为 64 个十六进制字符，得到 %d", len(h1))
	}
	if h1 == hashPassword("hunter2", randomHex(16)) {
		t.Error("不同盐应得到不同摘要")
	}
}

func TestTokenValidRules(t *testing.T) {
	now := time.Now().UnixMilli()
	cases := []struct {
		name string
		tok  store.Token
		ok   bool
	}{
		{"正常", store.Token{Enabled: true}, true},
		{"已禁用", store.Token{Enabled: false}, false},
		{"已过期", store.Token{Enabled: true, ExpiresAt: now - 1000}, false},
		{"未过期", store.Token{Enabled: true, ExpiresAt: now + 100000}, true},
		{"额度未满", store.Token{Enabled: true, QuotaLimit: 100, UsedQuota: 99}, true},
		{"额度用尽", store.Token{Enabled: true, QuotaLimit: 100, UsedQuota: 100}, false},
		{"额度超出", store.Token{Enabled: true, QuotaLimit: 100, UsedQuota: 150}, false},
		{"无额度限制", store.Token{Enabled: true, UsedQuota: 999999}, true},
	}
	for _, c := range cases {
		err := tokenValid(c.tok)
		if c.ok && err != nil {
			t.Errorf("%s: 应通过校验，却报错 %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: 应被拒绝，却通过了校验", c.name)
		}
	}
}

// 禁用、过期与未知密钥对外表现一致；额度不足单独提示。
func TestTokenErrorResponses(t *testing.T) {
	s, st := newTestServer(t, "token-uniform")
	key, err := s.EnsureDefaultToken()
	if err != nil {
		t.Fatal(err)
	}
	if key == "" {
		t.Fatal("首次启动应生成默认密钥")
	}
	gw := httptest.NewServer(s.Handler())
	defer gw.Close()

	call := func(k string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, gw.URL+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+k)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	checkInvalid := func(name, k, wantBody string) {
		t.Helper()
		code, body := call(k)
		if code != http.StatusUnauthorized {
			t.Errorf("%s: 应返回 401，得到 %d（%s）", name, code, body)
		}
		if !strings.Contains(body, `"code":"invalid_api_key"`) {
			t.Errorf("%s: 应返回 invalid_api_key，得到 %s", name, body)
		}
		for _, leaked := range []string{"禁用", "过期"} {
			if strings.Contains(body, leaked) {
				t.Errorf("%s: 响应泄露了密钥状态「%s」: %s", name, leaked, body)
			}
		}
		if wantBody != "" && body != wantBody {
			t.Errorf("%s: 响应应与未知密钥完全一致，得到 %s", name, body)
		}
	}

	_, unknownBody := call("sk-ldm-does-not-exist")
	checkInvalid("未知密钥", "sk-ldm-does-not-exist", "")

	tok, err := st.FindTokenByKey(key)
	if err != nil {
		t.Fatal(err)
	}
	restore := func() {
		tok.Enabled = true
		tok.ExpiresAt = 0
		tok.QuotaLimit = 0
		tok.UsedQuota = 0
		if err := st.SaveToken(tok); err != nil {
			t.Fatal(err)
		}
	}

	tok.Enabled = false
	if err := st.SaveToken(tok); err != nil {
		t.Fatal(err)
	}
	checkInvalid("已禁用", key, unknownBody)

	restore()
	tok.ExpiresAt = time.Now().Add(-time.Hour).UnixMilli()
	if err := st.SaveToken(tok); err != nil {
		t.Fatal(err)
	}
	checkInvalid("已过期", key, unknownBody)

	restore()
	tok.QuotaLimit = 100
	tok.UsedQuota = 100
	if err := st.SaveToken(tok); err != nil {
		t.Fatal(err)
	}
	code, body := call(key)
	if code != http.StatusForbidden {
		t.Errorf("额度不足: 应返回 403，得到 %d（%s）", code, body)
	}
	if !strings.Contains(body, "额度不足") || !strings.Contains(body, `"code":"insufficient_quota"`) {
		t.Errorf("额度不足: 应返回额度提示，得到 %s", body)
	}
}

func TestTokenAllowsModel(t *testing.T) {
	all := store.Token{}
	if !tokenAllowsModel(all, "任意模型") {
		t.Error("未设置限制时应允许所有模型")
	}
	limited := store.Token{AllowedModels: []string{"LDM", "A/c"}}
	if !tokenAllowsModel(limited, "LDM") {
		t.Error("白名单内的模型应被允许")
	}
	if !tokenAllowsModel(limited, "A/c") {
		t.Error("白名单内的模型应被允许")
	}
	if tokenAllowsModel(limited, "B/d") {
		t.Error("白名单外的模型应被拒绝")
	}
	wildcard := store.Token{AllowedModels: []string{"*"}}
	if !tokenAllowsModel(wildcard, "任意") {
		t.Error("通配符应允许所有模型")
	}
	if !tokenAllowsModel(wildcard, "渠道/含斜杠的模型") {
		t.Error("单独 * 应能匹配带 / 的模型 ID")
	}

	cases := []struct {
		pattern string
		model   string
		want    bool
	}{
		{"deepseek*", "deepseek-v4-pro", true},
		{"deepseek*", "ldm/deepseek-v4-pro", false},
		{"*deepseek", "ldm/deepseek", true},
		{"*deepseek", "deepseek-v4", false},
		{"*deepseek*", "懒大猫/deepseek-v4-pro", true},
		{"*deepseek*", "懒大猫/claude-sonnet-4", false},
		{"*a*b*", "x-a-y-b-z", true},
		{"*a*b*", "x-b-y-a-z", false},
		{"A/c*", "A/c", true},
		{"A/c*", "A/c2", true},
		{"A/c*", "A/d", false},
		{"DeepSeek*", "deepseek-v4", false},
	}
	for _, c := range cases {
		got := tokenAllowsModel(store.Token{AllowedModels: []string{c.pattern}}, c.model)
		if got != c.want {
			t.Errorf("通配 %q 匹配 %q: 期望 %v，得到 %v", c.pattern, c.model, c.want, got)
		}
	}
}

func TestTokenAllowsIP(t *testing.T) {
	if !tokenAllowsIP(store.Token{}, "203.0.113.9") {
		t.Error("未设置限制时应允许所有 IP")
	}
	cases := []struct {
		name  string
		rules []string
		ip    string
		want  bool
	}{
		{"精确 IPv4", []string{"203.0.113.9"}, "203.0.113.9", true},
		{"精确 IPv4 不匹配", []string{"203.0.113.9"}, "203.0.113.10", false},
		{"CIDR 命中", []string{"10.0.0.0/8"}, "10.24.5.6", true},
		{"CIDR 未命中", []string{"10.0.0.0/8"}, "11.0.0.1", false},
		{"尾部通配命中", []string{"192.168.1.*"}, "192.168.1.77", true},
		{"尾部通配未命中", []string{"192.168.1.*"}, "192.168.2.77", false},
		{"短通配", []string{"10.*"}, "10.1.2.3", true},
		{"IPv6 精确", []string{"2001:db8::1"}, "2001:db8::1", true},
		{"IPv6 CIDR", []string{"2001:db8::/32"}, "2001:db8::abcd", true},
		{"IPv4 映射地址", []string{"203.0.113.9"}, "::ffff:203.0.113.9", true},
		{"通配全部", []string{"*"}, "198.51.100.7", true},
		{"多规则任一命中", []string{"192.168.1.0/24", "203.0.113.9"}, "203.0.113.9", true},
		{"IPv6 不匹配 IPv4 通配", []string{"192.168.1.*"}, "2001:db8::1", false},
		{"来源 IP 为空", []string{"192.168.1.*"}, "", false},
		{"非法规则不匹配", []string{"not-an-ip"}, "203.0.113.9", false},
		{"异常规则不越界", []string{"1.2.3.4.5"}, "1.2.3.4", false},
	}
	for _, c := range cases {
		if got := tokenAllowsIP(store.Token{AllowedIPs: c.rules}, c.ip); got != c.want {
			t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, got)
		}
	}
}

func TestNormalizeIPRules(t *testing.T) {
	got, err := normalizeIPRules([]string{
		" 192.168.1.10 ", "", "10.0.0.0/8", "192.168.1.10", "203.0.113.*", "2001:db8::/32", "*",
	})
	if err != nil {
		t.Fatalf("合法规则不应报错: %v", err)
	}
	want := []string{"192.168.1.10", "10.0.0.0/8", "203.0.113.*", "2001:db8::/32", "*"}
	if len(got) != len(want) {
		t.Fatalf("规则数量不对，得到 %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 条规则应为 %q，得到 %q", i, want[i], got[i])
		}
	}
	for _, bad := range []string{"999.1.1.1", "192.168.1.*.2", "192.*.1.1", "abc", "10.0.0.0/33", "192.168.1.2*"} {
		if _, err := normalizeIPRules([]string{bad}); err == nil {
			t.Errorf("非法规则 %q 应被拒绝", bad)
		}
	}
}

func TestRequestIP(t *testing.T) {
	cases := []struct {
		name, remote, xff, xreal, want string
	}{
		{"公网直连忽略代理头", "8.8.8.8:1234", "1.1.1.1", "", "8.8.8.8"},
		{"本机代理取 XFF 最后一跳", "127.0.0.1:1234", "1.1.1.1, 203.0.113.9", "", "203.0.113.9"},
		{"内网代理使用 X-Real-IP", "172.17.0.1:1234", "", "203.0.113.10", "203.0.113.10"},
		{"非法 XFF 回退直连地址", "127.0.0.1:1234", "not-an-ip", "", "127.0.0.1"},
		{"没有端口", "203.0.113.9", "", "", "203.0.113.9"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if c.xreal != "" {
			r.Header.Set("X-Real-Ip", c.xreal)
		}
		if got := requestIP(r); got != c.want {
			t.Errorf("%s: 期望 %q，得到 %q", c.name, c.want, got)
		}
	}
}

// IP 白名单不命中时返回 403，命中时正常放行。
func TestTokenIPRestriction(t *testing.T) {
	s, st := newTestServer(t, "token-ip")
	key, err := s.EnsureDefaultToken()
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(s.Handler())
	defer gw.Close()

	call := func() (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, gw.URL+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	tok, err := st.FindTokenByKey(key)
	if err != nil {
		t.Fatal(err)
	}
	tok.AllowedIPs = []string{"203.0.113.9"}
	if err := st.SaveToken(tok); err != nil {
		t.Fatal(err)
	}
	code, body := call()
	if code != http.StatusForbidden || !strings.Contains(body, `"code":"ip_not_allowed"`) ||
		!strings.Contains(body, "你的IP不在令牌允许访问名单") {
		t.Errorf("白名单外应返回 403 ip_not_allowed 与指定文案，得到 %d（%s）", code, body)
	}

	tok.AllowedIPs = []string{"127.0.0.1"}
	if err := st.SaveToken(tok); err != nil {
		t.Fatal(err)
	}
	code, body = call()
	if code != http.StatusOK {
		t.Errorf("白名单内应正常返回，得到 %d（%s）", code, body)
	}
}

// 管理接口只能由登录会话访问。API 密钥是调用方调模型用的，
// 即使密钥有效（甚至被禁用）也不能获得任何管理权限。
func TestAdminEndpointsRequireSessionCookie(t *testing.T) {
	s, st := newTestServer(t, "auth-admin")
	key, err := s.EnsureDefaultToken()
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(s.Handler())
	defer gw.Close()

	do := func(path, apiKey string, cookie *http.Cookie) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, gw.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	// API 密钥仍然可以正常获取模型列表
	if code := do("/v1/models", key, nil); code != http.StatusOK {
		t.Fatalf("API 密钥调用 /v1/models 应成功，得到 %d", code)
	}
	// 但所有管理接口都必须拒绝 API 密钥
	for _, path := range []string{"/api/channels", "/api/tokens", "/api/auth/me"} {
		if code := do(path, key, nil); code != http.StatusUnauthorized {
			t.Errorf("API 密钥访问 %s 应返回 401，得到 %d", path, code)
		}
	}

	// 密钥被禁用后同样不能访问管理接口
	tok, err := st.FindTokenByKey(key)
	if err != nil {
		t.Fatal(err)
	}
	tok.Enabled = false
	if err := st.SaveToken(tok); err != nil {
		t.Fatal(err)
	}
	if code := do("/api/channels", key, nil); code != http.StatusUnauthorized {
		t.Errorf("已禁用密钥访问管理接口应返回 401，得到 %d", code)
	}

	// 登录会话仍然可以正常访问
	sess, err := s.issueSession()
	if err != nil {
		t.Fatal(err)
	}
	if code := do("/api/channels", "", &http.Cookie{Name: sessionCookie, Value: sess}); code != http.StatusOK {
		t.Errorf("登录会话访问管理接口应成功，得到 %d", code)
	}
}

// 改密后所有旧会话必须立即失效。
func TestPasswordChangeInvalidatesSessions(t *testing.T) {
	s, _ := newTestServer(t, "pwd-sessions")
	old, err := s.issueSession()
	if err != nil {
		t.Fatal(err)
	}
	if !s.verifySession(old) {
		t.Fatal("改密前的会话应有效")
	}
	if err := s.SetPassword("newpass123"); err != nil {
		t.Fatal(err)
	}
	if s.verifySession(old) {
		t.Error("改密后旧会话应立即失效")
	}
	fresh, err := s.issueSession()
	if err != nil {
		t.Fatal(err)
	}
	if !s.verifySession(fresh) {
		t.Error("改密后新签发的会话应有效")
	}
	if !s.CheckPassword("newpass123") {
		t.Error("新密码应能通过校验")
	}
}

// 保存渠道的响应不能回传明文上游密钥。
func TestSaveChannelResponseMasksAPIKey(t *testing.T) {
	s, st := newTestServer(t, "channel-mask")
	now := time.Now().UnixMilli()
	const rawKey = "sk-upstream-secret-123456"
	if err := st.SaveChannel(store.Channel{
		ID: "c", Name: "渠道", Type: store.ChannelOpenAI, BaseURL: "https://example.com",
		APIKey: rawKey, Models: []string{"m"}, Enabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPut, "/api/channels/c", strings.NewReader("{}"))
	req.SetPathValue("id", "c")
	rec := httptest.NewRecorder()
	s.saveChannel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), rawKey) {
		t.Error("响应不应包含明文上游密钥")
	}
	var resp struct {
		Channel store.Channel `json:"channel"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Channel.APIKey != maskKey(rawKey) {
		t.Errorf("密钥应脱敏为 %q，得到 %q", maskKey(rawKey), resp.Channel.APIKey)
	}
}

// 两列 Key 表格：只改备注时前端不提交 Key（只带下标），后端必须保持原 Key；
// 即使误传了掩码，也按下标还原，绝不会把掩码当成新 Key 存下来。
func TestSaveChannelKeyRowsTwoColumns(t *testing.T) {
	s, st := newTestServer(t, "channel-keys")

	call := func(payload string) (channelView, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/channels/c", strings.NewReader(payload))
		req.SetPathValue("id", "c")
		rec := httptest.NewRecorder()
		s.saveChannel(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Channel channelView `json:"channel"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Channel, rec.Body.String()
	}
	stored := func() []store.ChannelKey {
		t.Helper()
		ch, err := st.GetChannel("c")
		if err != nil {
			t.Fatal(err)
		}
		return ch.KeyList()
	}
	checkStored := func(want ...store.ChannelKey) {
		t.Helper()
		got := stored()
		if len(got) != len(want) {
			t.Fatalf("Key 数量错误，得到 %+v，期望 %+v", got, want)
		}
		for i := range want {
			if got[i].Key != want[i].Key || got[i].Note != want[i].Note {
				t.Fatalf("第 %d 个 Key 错误，得到 %+v，期望 %+v", i, got[i], want[i])
			}
		}
	}

	// 新建：两列分别提交 Key 和备注，显式开启多 Key 模式。
	view, rawBody := call(`{"id":"c","name":"渠道","type":"openai","base_url":"https://example.com",
		"key_rows":[
			{"key":"sk-main-12345678","note":"主账号"},
			{"key":"sk-backup-12345678","note":""}
		],
		"multi_key":true,
		"key_mode":"random","key_affinity":true,"key_cooldown_sec":60,"key_cooldown_reset":true,
		"models":["m"],"enabled":true}`)
	if strings.Contains(rawBody, "sk-main-12345678") || strings.Contains(rawBody, "sk-backup-12345678") {
		t.Fatal("响应不应包含明文上游密钥")
	}
	if !view.MultiKeyEnabled {
		t.Error("显式开启多 Key 后 multi_key_enabled 应为 true")
	}
	if view.APIKey != "sk-m****5678" {
		t.Errorf("api_key 应脱敏，得到 %q", view.APIKey)
	}
	if len(view.KeyRows) != 2 ||
		view.KeyRows[0].Index != 0 || view.KeyRows[0].Masked != "sk-m****5678" || view.KeyRows[0].Note != "主账号" ||
		view.KeyRows[1].Index != 1 || view.KeyRows[1].Masked != "sk-b****5678" || view.KeyRows[1].Note != "" {
		t.Fatalf("key_rows 脱敏结果错误: %+v", view.KeyRows)
	}
	checkStored(
		store.ChannelKey{Key: "sk-main-12345678", Note: "主账号"},
		store.ChannelKey{Key: "sk-backup-12345678"},
	)
	ch, _ := st.GetChannel("c")
	if ch.APIKey != "sk-main-12345678" || ch.KeyMode != store.KeyModeRandom || !ch.KeyAffinity || ch.KeyCooldownSec == nil || *ch.KeyCooldownSec != 60 || !ch.KeyCooldownReset {
		t.Errorf("Key 配置保存错误: %+v", ch)
	}

	// 只改备注：请求里没有 key 字段，Key 必须保持不变。
	view, _ = call(`{"key_rows":[
		{"index":0,"note":"主账号（改）"},
		{"index":1,"note":"备用"}
	],"key_mode":"sequential"}`)
	checkStored(
		store.ChannelKey{Key: "sk-main-12345678", Note: "主账号（改）"},
		store.ChannelKey{Key: "sk-backup-12345678", Note: "备用"},
	)
	if len(view.KeyRows) != 2 || view.KeyRows[0].Note != "主账号（改）" || view.KeyRows[1].Note != "备用" {
		t.Errorf("响应里的备注未更新: %+v", view.KeyRows)
	}
	ch, _ = st.GetChannel("c")
	if ch.KeyMode != store.KeyModeSequential || !ch.KeyAffinity || ch.KeyCooldownSec == nil || *ch.KeyCooldownSec != 60 || !ch.KeyCooldownReset {
		t.Errorf("未提交的调度字段不应被覆盖: %+v", ch)
	}

	// 防御：即使前端误把掩码当成 Key 提交，也按下标还原，不能存下 "sk-m****5678"。
	call(`{"key_rows":[{"index":0,"key":"sk-m****5678","note":"主账号（改）"},{"index":1}]}`)
	checkStored(
		store.ChannelKey{Key: "sk-main-12345678", Note: "主账号（改）"},
		store.ChannelKey{Key: "sk-backup-12345678", Note: "备用"},
	)

	// 主动替换某个位置的 Key：带下标 + 新明文 Key。
	call(`{"key_rows":[{"index":0,"key":"sk-new-1234567890","note":"新主账号"},{"index":1}]}`)
	checkStored(
		store.ChannelKey{Key: "sk-new-1234567890", Note: "新主账号"},
		store.ChannelKey{Key: "sk-backup-12345678", Note: "备用"},
	)

	// 删除一行：不提交该下标即删除对应 Key。
	call(`{"key_rows":[{"index":1,"note":"备用"}]}`)
	checkStored(store.ChannelKey{Key: "sk-backup-12345678", Note: "备用"})
	ch, _ = st.GetChannel("c")
	if ch.APIKey != "sk-backup-12345678" {
		t.Errorf("api_key 应同步为剩余的第一个 Key，得到 %q", ch.APIKey)
	}

	// remove=true 也用于显式删除。
	call(`{"key_rows":[{"index":0,"remove":true}]}`)
	checkStored()
}

// 多 Key 模式默认关闭：关闭只影响调度，提交的多行 Key 仍然全部保存。
func TestSaveChannelMultiKeyDefaultsOffKeepsKeys(t *testing.T) {
	s, st := newTestServer(t, "channel-multikey-default")
	req := httptest.NewRequest(http.MethodPut, "/api/channels/c", strings.NewReader(`{
		"id":"c","type":"openai","base_url":"https://example.com",
		"key_rows":[
			{"key":"sk-first-12345678","note":"主账号"},
			{"key":"sk-second-12345678","note":"备用"}
		]
	}`))
	req.SetPathValue("id", "c")
	rec := httptest.NewRecorder()
	s.saveChannel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Channel channelView `json:"channel"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Channel.MultiKeyEnabled {
		t.Error("新建渠道默认应关闭多 Key 模式")
	}
	ch, err := st.GetChannel("c")
	if err != nil {
		t.Fatal(err)
	}
	keys := ch.KeyList()
	if len(keys) != 2 {
		t.Fatalf("关闭多 Key 模式不应删除其余 Key，得到 %+v", keys)
	}
	if keys[0].Key != "sk-first-12345678" || keys[0].Note != "主账号" {
		t.Errorf("第一个 Key 及其备注保存错误，得到 %+v", keys[0])
	}
	if keys[1].Key != "sk-second-12345678" || keys[1].Note != "备用" {
		t.Errorf("第二个 Key 及其备注保存错误，得到 %+v", keys[1])
	}
	if ch.APIKey != "sk-first-12345678" {
		t.Errorf("api_key 应同步为第一个 Key，得到 %q", ch.APIKey)
	}
}

// 密码错误时应按配置的延迟返回。
func TestLoginWrongPasswordDelays(t *testing.T) {
	s, _ := newTestServer(t, "login-delay")
	oldDelay := loginFailureDelay
	loginFailureDelay = 20 * time.Millisecond
	defer func() { loginFailureDelay = oldDelay }()

	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"password":"wrong"}`))
	rec := httptest.NewRecorder()
	start := time.Now()
	s.handleLogin(rec, req)
	elapsed := time.Since(start)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误密码应返回 401，得到 %d", rec.Code)
	}
	if elapsed < loginFailureDelay {
		t.Errorf("错误密码应至少延迟 %v，实际 %v", loginFailureDelay, elapsed)
	}
}

func TestLoginLimiterSlidingWindow(t *testing.T) {
	l := newLoginLimiter()
	now := time.Now()
	for i := 0; i < loginMaxAttempts; i++ {
		if ok, _ := l.allow("1.2.3.4", now); !ok {
			t.Fatalf("第 %d 次尝试应被允许", i+1)
		}
	}
	if ok, retry := l.allow("1.2.3.4", now); ok || retry <= 0 {
		t.Errorf("第 %d 次尝试应被拒绝并给出等待时间，得到 ok=%v retry=%v", loginMaxAttempts+1, ok, retry)
	}
	// 其他 IP 不受影响
	if ok, _ := l.allow("5.6.7.8", now); !ok {
		t.Error("不同 IP 应各自计数")
	}
	// 窗口过去后恢复
	if ok, _ := l.allow("1.2.3.4", now.Add(loginWindow+time.Second)); !ok {
		t.Error("窗口过后应恢复")
	}
}

func TestLoginHandlerRateLimit(t *testing.T) {
	s, _ := newTestServer(t, "login-rate")
	oldDelay := loginFailureDelay
	loginFailureDelay = time.Millisecond
	defer func() { loginFailureDelay = oldDelay }()

	do := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"password":"wrong"}`))
		rec := httptest.NewRecorder()
		s.handleLogin(rec, req)
		return rec
	}
	for i := 0; i < loginMaxAttempts; i++ {
		if rec := do(); rec.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次应返回 401，得到 %d", i+1, rec.Code)
		}
	}
	rec := do()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("第 %d 次应返回 429，得到 %d", loginMaxAttempts+1, rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("限流响应应带 Retry-After")
	}
}

func TestValidateChannelID(t *testing.T) {
	ok := []string{"A", "openai-main", "渠道1", "a_b.c"}
	for _, id := range ok {
		if err := validateChannelID(id); err != nil {
			t.Errorf("%q 应合法，却报错 %v", id, err)
		}
	}
	bad := []string{"", "A/B", "a b", "x\ty"}
	for _, id := range bad {
		if err := validateChannelID(id); err == nil {
			t.Errorf("%q 应被拒绝", id)
		}
	}
	if err := validateChannelID(string(make([]byte, 65))); err == nil {
		t.Error("超长 ID 应被拒绝")
	}
}

func TestNormalizeModelNames(t *testing.T) {
	got, err := normalizeModelNames([]string{"a,b,c"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Errorf("逗号分隔应解析出 3 个模型，得到 %v", got)
	}

	got, _ = normalizeModelNames([]string{"a\nb\r\nc;d", "a"})
	want := []string{"a", "b", "c", "d"}
	if len(got) != len(want) {
		t.Fatalf("换行/分号/去重后应有 %d 个，得到 %v", len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 个应为 %s，得到 %s", i, want[i], got[i])
		}
	}

	got, _ = normalizeModelNames([]string{"  ", "", "  x  "})
	if len(got) != 1 || got[0] != "x" {
		t.Errorf("应忽略空白项并 trim，得到 %v", got)
	}
}

func TestSplitChannelModel(t *testing.T) {
	cases := []struct {
		in string
		ch string
		up string
		ok bool
	}{
		{"A/a", "A", "a", true},
		{"A/deepseek/chat", "A", "deepseek/chat", true},
		{"A", "", "", false},
		{"/a", "", "", false},
		{"A/", "", "", false},
		{"", "", "", false},
	}
	for _, c := range cases {
		ch, up, ok := splitChannelModel(c.in)
		if ok != c.ok || ch != c.ch || up != c.up {
			t.Errorf("splitChannelModel(%q) = (%q,%q,%v)，期望 (%q,%q,%v)", c.in, ch, up, ok, c.ch, c.up, c.ok)
		}
	}
}

func TestSessionRoundTrip(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/s.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := New(st)

	token, err := s.issueSession()
	if err != nil {
		t.Fatal(err)
	}
	if !s.verifySession(token) {
		t.Error("刚签发的会话应校验通过")
	}
	if s.verifySession(token + "x") {
		t.Error("被篡改的会话不应通过校验")
	}
	if s.verifySession("garbage") {
		t.Error("格式错误的会话不应通过校验")
	}
	if s.verifySession("") {
		t.Error("空会话不应通过校验")
	}
}

func TestDefaultPasswordBootstrap(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/p.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := New(st)

	isDefault, err := s.EnsureDefaultPassword()
	if err != nil {
		t.Fatal(err)
	}
	if !isDefault {
		t.Error("首次启动应写入默认密码")
	}
	if !s.CheckPassword(DefaultPassword) {
		t.Error("默认密码应为 " + DefaultPassword)
	}
	if s.CheckPassword("wrong") {
		t.Error("错误密码不应通过")
	}
	if err := s.SetPassword("newpass123"); err != nil {
		t.Fatal(err)
	}
	if s.CheckPassword(DefaultPassword) {
		t.Error("改密后旧密码不应再有效")
	}
	if !s.CheckPassword("newpass123") {
		t.Error("新密码应生效")
	}
	if err := s.SetPassword("abc"); err == nil {
		t.Error("过短的密码应被拒绝")
	}
}

func TestEnsureDefaultTokenOnlyOnce(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := New(st)

	key, err := s.EnsureDefaultToken()
	if err != nil {
		t.Fatal(err)
	}
	if key == "" {
		t.Fatal("首次调用应生成密钥")
	}
	if len(key) < 12 {
		t.Errorf("密钥过短: %q", key)
	}
	again, err := s.EnsureDefaultToken()
	if err != nil {
		t.Fatal(err)
	}
	if again != "" {
		t.Error("已有密钥时不应重复生成")
	}
	tokens, _ := st.ListTokens()
	if len(tokens) != 1 {
		t.Errorf("应只有一个密钥，实际 %d", len(tokens))
	}
}

func TestAtoiDefault(t *testing.T) {
	cases := []struct {
		in   string
		def  int
		want int
	}{
		{"", 5, 5},
		{"abc", 5, 5},
		{"12", 5, 12},
		{"-3", 5, -3},
		{"1x", 5, 5},
	}
	for _, c := range cases {
		if got := atoiDefault(c.in, c.def); got != c.want {
			t.Errorf("atoiDefault(%q,%d) = %d，期望 %d", c.in, c.def, got, c.want)
		}
	}
}

func TestParseModelIDs(t *testing.T) {
	openai := []byte(`{"object":"list","data":[{"id":"gpt-4o"},{"id":"o3-mini"}]}`)
	got := parseModelIDs(openai)
	if len(got) != 2 || got[0] != "gpt-4o" {
		t.Errorf("OpenAI 格式解析失败: %v", got)
	}
	gemini := []byte(`{"models":[{"name":"models/gemini-2.0-flash"},{"name":"models/gemini-1.5-pro"}]}`)
	got = parseModelIDs(gemini)
	if len(got) != 2 || got[0] != "gemini-2.0-flash" {
		t.Errorf("Gemini 格式解析失败: %v", got)
	}
	// 火山方舟会返回已下线模型，status=Shutdown 的不应出现在列表里
	ark := []byte(`{"data":[{"id":"doubao-live"},{"id":"doubao-old","status":"Shutdown"}]}`)
	got = parseModelIDs(ark)
	if len(got) != 1 || got[0] != "doubao-live" {
		t.Errorf("方舟模型列表应过滤已下线模型: %v", got)
	}
	if got := parseModelIDs([]byte(`{}`)); got != nil {
		t.Errorf("空响应应返回 nil，得到 %v", got)
	}
}

func TestMaskKey(t *testing.T) {
	if got := maskKey(""); got != "" {
		t.Errorf("空密钥应返回空串，得到 %q", got)
	}
	if got := maskKey("short"); got != "****" {
		t.Errorf("短密钥应完全掩码，得到 %q", got)
	}
	got := maskKey("sk-1234567890abcdef")
	if got == "sk-1234567890abcdef" {
		t.Error("密钥不应被原样返回")
	}
	if got[:3] != "sk-" || got[len(got)-4:] != "cdef" {
		t.Errorf("掩码应保留首尾，得到 %q", got)
	}
}

// ---------- 渠道模型探测 ----------

// fakeModelsServer 返回一个假的模型列表上游，并记录收到的 Authorization 头。
func fakeModelsServer(seenAuth *string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		if seenAuth != nil {
			*seenAuth = r.Header.Get("Authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"object":"list","data":[{"id":"a"},{"id":"b"}]}`))
	}))
}

func newTestServer(t *testing.T, name string) (*Server, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/" + name + ".db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(st), st
}

func TestServeModelListIncludesUnlistedChannelModels(t *testing.T) {
	s, st := newTestServer(t, "model-list-unlisted-channel")
	now := time.Now().UnixMilli()
	if err := st.SaveChannel(store.Channel{
		ID: "A", Name: "主线路", Type: store.ChannelOpenAI,
		BaseURL: "https://a.example.com", APIKey: "sk-a",
		Models: []string{"a", "deepseek/chat", "hidden"}, Enabled: true,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(store.Model{
		ID: "A/a", Type: store.ModelTypeChannel, ChannelID: "A", Upstream: "a",
		Enabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(store.Model{
		ID: "A/hidden", Type: store.ModelTypeChannel, ChannelID: "A", Upstream: "hidden",
		Enabled: false, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSettings(store.Settings{AllowUnlistedChannelModels: true}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	s.serveModelList(rec, store.Token{})
	if rec.Code != http.StatusOK {
		t.Fatalf("模型列表应返回 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, item := range out.Data {
		counts[item.ID]++
	}
	if counts["A/a"] != 1 {
		t.Errorf("已登记模型应出现且只能出现一次，实际 %d 次", counts["A/a"])
	}
	if counts["A/deepseek/chat"] != 1 {
		t.Errorf("未登记渠道模型应出现一次，实际 %d 次", counts["A/deepseek/chat"])
	}
	if counts["A/hidden"] != 0 {
		t.Errorf("已保存但禁用的模型不应被兜底展示，实际 %d 次", counts["A/hidden"])
	}

	if err := st.SaveSettings(store.Settings{}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	s.serveModelList(rec, store.Token{})
	if strings.Contains(rec.Body.String(), "A/deepseek/chat") {
		t.Error("关闭开关后不应展示未登记渠道模型")
	}
}

func callDiscover(t *testing.T, s *Server, payload map[string]any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/api/channels/discover", strings.NewReader(string(raw)))
	rec := httptest.NewRecorder()
	s.discoverChannelModels(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// 渠道还没保存时就应该能拉取模型列表，这是解开「要获取模型必须先保存」死循环的关键。
func TestDiscoverWorksBeforeChannelIsSaved(t *testing.T) {
	srv := fakeModelsServer(nil)
	defer srv.Close()
	s, st := newTestServer(t, "d1")

	code, out := callDiscover(t, s, map[string]any{
		"id": "A", "type": "openai", "base_url": srv.URL, "api_key": "sk-live",
	})
	if code != http.StatusOK {
		t.Fatalf("状态码 %d: %v", code, out)
	}
	models, _ := out["models"].([]any)
	if len(models) != 2 {
		t.Fatalf("应返回 2 个模型，得到 %v", out["models"])
	}
	// 探测不应该产生副作用
	if _, err := st.GetChannel("A"); err != store.ErrNotFound {
		t.Error("探测不应该把渠道写进数据库")
	}
}

// 编辑已保存渠道时表单里显示的是掩码密钥，此时应回退到保存的真实密钥。
func TestDiscoverFallsBackToSavedKey(t *testing.T) {
	var seenAuth string
	srv := fakeModelsServer(&seenAuth)
	defer srv.Close()
	s, st := newTestServer(t, "d2")

	if err := st.SaveChannel(store.Channel{
		ID: "A", Type: store.ChannelOpenAI, BaseURL: srv.URL, APIKey: "sk-real-secret", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	code, out := callDiscover(t, s, map[string]any{
		"id": "A", "type": "openai", "base_url": srv.URL, "api_key": "sk-r****cret",
	})
	if code != http.StatusOK {
		t.Fatalf("状态码 %d: %v", code, out)
	}
	if seenAuth != "Bearer sk-real-secret" {
		t.Errorf("应使用已保存的真实密钥，上游实际收到 %q", seenAuth)
	}
}

// 模型列表接口失败时必须把上游原文透出来，不能被「渠道未配置任何模型」这类通用提示盖掉。
func TestDiscoverSurfacesUpstreamListError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":{"message":"Incorrect API key provided: sk-test","type":"invalid_request_error"}}`))
	}))
	defer srv.Close()
	s, _ := newTestServer(t, "d6")

	code, out := callDiscover(t, s, map[string]any{
		"id": "A", "type": "openai", "base_url": srv.URL, "api_key": "sk-test",
	})
	if code != http.StatusBadGateway {
		t.Fatalf("状态码 %d: %v", code, out)
	}
	errObj, _ := out["error"].(map[string]any)
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, "401") || !strings.Contains(msg, "Incorrect API key provided") {
		t.Fatalf("应透出上游原始错误，得到 %q", msg)
	}
	if strings.Contains(msg, "渠道未配置任何模型") {
		t.Fatalf("通用提示不应盖住上游错误，得到 %q", msg)
	}
}

func TestDiscoverRejectsIncompleteInput(t *testing.T) {
	s, _ := newTestServer(t, "d3")

	if code, _ := callDiscover(t, s, map[string]any{"id": "A", "type": "openai"}); code != http.StatusBadRequest {
		t.Errorf("地址与密钥都为空时应返回 400，得到 %d", code)
	}
	code, _ := callDiscover(t, s, map[string]any{
		"id": "A", "type": "not-a-real-type", "base_url": "http://x", "api_key": "k",
	})
	if code != http.StatusBadRequest {
		t.Errorf("未知渠道类型应返回 400，得到 %d", code)
	}
}

// 空模型列表的渠道必须能保存，否则「先建渠道后补模型」的流程走不通。
func TestSaveChannelWithNoModels(t *testing.T) {
	s, st := newTestServer(t, "d4")

	raw, _ := json.Marshal(map[string]any{
		"id": "B", "name": "备用", "type": "openai",
		"base_url": "http://127.0.0.1:1/v1", "api_key": "k", "models": []string{},
	})
	req := httptest.NewRequest(http.MethodPut, "/api/channels/B", strings.NewReader(string(raw)))
	req.SetPathValue("id", "B")
	rec := httptest.NewRecorder()
	s.saveChannel(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("空模型渠道应能保存，状态码 %d: %s", rec.Code, rec.Body.String())
	}
	ch, err := st.GetChannel("B")
	if err != nil {
		t.Fatal(err)
	}
	if len(ch.Models) != 0 {
		t.Errorf("模型列表应为空，得到 %v", ch.Models)
	}
}

// 渠道列表要同时给出原始模型名和派生 ID：前端展示前者，模型管理使用后者。
func TestChannelListExposesRawModelNames(t *testing.T) {
	s, st := newTestServer(t, "d5")
	if err := st.SaveChannel(store.Channel{
		ID: "A", Type: store.ChannelOpenAI, BaseURL: "http://x", APIKey: "k",
		Models: []string{"a", "b"}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/channels", nil)
	rec := httptest.NewRecorder()
	s.listChannels(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d", rec.Code)
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("应返回 1 个渠道，得到 %d", len(items))
	}
	models, _ := items[0]["models"].([]any)
	if len(models) != 2 || models[0] != "a" {
		t.Errorf("原始模型名应为 [a b]，得到 %v", items[0]["models"])
	}
	ids, _ := items[0]["channel_models"].([]any)
	if len(ids) != 2 || ids[0] != "A/a" {
		t.Errorf("派生 ID 应为 [A/a A/b]，得到 %v", items[0]["channel_models"])
	}
}

// 自定义模型的可用性按「至少一条路由可用」判断：
// 调度会跳过渠道禁用的条目，不能因为部分条目不可用就把整个模型标成不可用。
func TestCustomModelReadyIfAnyRouteChannelEnabled(t *testing.T) {
	s, st := newTestServer(t, "ready1")
	if err := st.SaveChannel(store.Channel{
		ID: "on", Type: store.ChannelOpenAI, BaseURL: "http://x", APIKey: "k",
		Models: []string{"a"}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveChannel(store.Channel{
		ID: "off", Type: store.ChannelOpenAI, BaseURL: "http://x", APIKey: "k",
		Models: []string{"b"}, Enabled: false,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(store.Model{
		ID: "all", Type: store.ModelTypeCustom, Enabled: true,
		Routes: []store.Route{
			{ChannelID: "off", Upstream: "b"},
			{ChannelID: "on", Upstream: "a"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(store.Model{
		ID: "down", Type: store.ModelTypeCustom, Enabled: true,
		Routes: []store.Route{{ChannelID: "off", Upstream: "b"}},
	}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	s.listModels(rec, httptest.NewRequest(http.MethodGet, "/api/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d", rec.Code)
	}
	type routeOut struct {
		ChannelID    string `json:"channel_id"`
		ChannelReady bool   `json:"channel_ready"`
	}
	type modelOut struct {
		ID           string     `json:"id"`
		ChannelReady bool       `json:"channel_ready"`
		Routes       []routeOut `json:"routes"`
	}
	var items []modelOut
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	byID := map[string]modelOut{}
	for _, it := range items {
		byID[it.ID] = it
	}
	if !byID["all"].ChannelReady {
		t.Error("有一条渠道可用时，自定义模型应标记为可用")
	}
	if byID["down"].ChannelReady {
		t.Error("所有路由渠道都禁用时，自定义模型应标记为不可用")
	}
	for _, rt := range byID["all"].Routes {
		if rt.ChannelID == "off" && rt.ChannelReady {
			t.Error("禁用渠道的路由应单独标记为不可用")
		}
	}
}

// 接口地址必须显式填写，网关不会回退到官方地址。
func TestSaveChannelRequiresBaseURL(t *testing.T) {
	s, st := newTestServer(t, "u1")

	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{"地址为空", map[string]any{"id": "A", "type": "openai", "api_key": "k", "models": []string{}}},
		{"地址只有空白", map[string]any{"id": "A", "type": "openai", "base_url": "   ", "api_key": "k"}},
		{"地址缺少协议头", map[string]any{"id": "A", "type": "openai", "base_url": "api.openai.com", "api_key": "k"}},
	} {
		raw, _ := json.Marshal(tc.payload)
		req := httptest.NewRequest(http.MethodPut, "/api/channels/A", strings.NewReader(string(raw)))
		req.SetPathValue("id", "A")
		rec := httptest.NewRecorder()
		s.saveChannel(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s：应被拒绝，得到状态码 %d", tc.name, rec.Code)
		}
	}
	if _, err := st.GetChannel("A"); err != store.ErrNotFound {
		t.Error("被拒绝的渠道不应落库")
	}
}

// 渠道列表页的启停开关只提交 enabled：未提交的字段必须保持原值，
// 不能被空值覆盖（否则禁用渠道会误报「接口地址不能为空」）。
func TestSaveChannelPartialUpdate(t *testing.T) {
	s, st := newTestServer(t, "u4")

	if err := st.SaveChannel(store.Channel{
		ID: "A", Name: "主线路", Type: store.ChannelOpenAI,
		BaseURL: "https://api.example.com/v1", APIKey: "sk-live",
		Models: []string{"a", "b"}, Enabled: true,
		Headers: map[string]string{"X-Test": "1"}, Remark: "备注",
	}); err != nil {
		t.Fatal(err)
	}

	raw, _ := json.Marshal(map[string]any{"id": "A", "enabled": false})
	req := httptest.NewRequest(http.MethodPut, "/api/channels/A", strings.NewReader(string(raw)))
	req.SetPathValue("id", "A")
	rec := httptest.NewRecorder()
	s.saveChannel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("仅提交 enabled 应能成功，状态码 %d: %s", rec.Code, rec.Body.String())
	}

	ch, err := st.GetChannel("A")
	if err != nil {
		t.Fatal(err)
	}
	if ch.Enabled {
		t.Error("enabled=false 应已生效")
	}
	if ch.BaseURL != "https://api.example.com/v1" || ch.Name != "主线路" || ch.Remark != "备注" {
		t.Errorf("未提交的字符串字段不应被覆盖，得到 %+v", ch)
	}
	if len(ch.Models) != 2 || ch.Models[0] != "a" {
		t.Errorf("未提交的模型列表不应被清空，得到 %v", ch.Models)
	}
	if ch.Headers["X-Test"] != "1" {
		t.Errorf("未提交的请求头不应被清空，得到 %v", ch.Headers)
	}
	if ch.APIKey != "sk-live" {
		t.Errorf("未提交的密钥不应被覆盖，得到 %q", ch.APIKey)
	}
}

// 显式提交空字符串才允许清空可选字段；接口地址例外，永远不能为空。
func TestSaveChannelExplicitClear(t *testing.T) {
	s, st := newTestServer(t, "u5")

	if err := st.SaveChannel(store.Channel{
		ID: "A", Name: "旧名", Type: store.ChannelOpenAI,
		BaseURL: "https://api.example.com/v1", APIKey: "sk-live",
		Models: []string{"a"}, Remark: "旧备注",
	}); err != nil {
		t.Fatal(err)
	}

	raw, _ := json.Marshal(map[string]any{
		"id": "A", "name": "", "remark": "", "models": []string{}, "base_url": "https://new.example.com",
	})
	req := httptest.NewRequest(http.MethodPut, "/api/channels/A", strings.NewReader(string(raw)))
	req.SetPathValue("id", "A")
	rec := httptest.NewRecorder()
	s.saveChannel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("显式清空可选字段应能保存，状态码 %d: %s", rec.Code, rec.Body.String())
	}
	ch, err := st.GetChannel("A")
	if err != nil {
		t.Fatal(err)
	}
	if ch.Name != "" || ch.Remark != "" || len(ch.Models) != 0 {
		t.Errorf("显式空值应清空可选字段，得到 %+v", ch)
	}
	if ch.BaseURL != "https://new.example.com" {
		t.Errorf("接口地址应更新为新值，得到 %q", ch.BaseURL)
	}

	// 接口地址显式提交空值依旧拒绝
	raw, _ = json.Marshal(map[string]any{"id": "A", "base_url": "   "})
	req = httptest.NewRequest(http.MethodPut, "/api/channels/A", strings.NewReader(string(raw)))
	req.SetPathValue("id", "A")
	rec = httptest.NewRecorder()
	s.saveChannel(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("显式提交空接口地址应被拒绝，得到 %d", rec.Code)
	}
}

// 渠道里删掉模型名时，不应直接改动模型管理：
// 先把仍被引用的条目录出来，等用户确认后再清理。
func TestChannelUpdateKeepsModelRefsUntilConfirmed(t *testing.T) {
	s, st := newTestServer(t, "refs1")

	if err := st.SaveChannel(store.Channel{
		ID: "A", Name: "主线路", Type: store.ChannelOpenAI,
		BaseURL: "https://api.example.com", APIKey: "sk-live",
		Models: []string{"a", "b"}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	for _, up := range []string{"a", "b"} {
		if err := st.SaveModel(store.Model{
			ID: "A/" + up, Type: store.ModelTypeChannel, ChannelID: "A", Upstream: up, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SaveModel(store.Model{
		ID: "router", Type: store.ModelTypeCustom, Enabled: true,
		Routes: []store.Route{
			{ChannelID: "A", Upstream: "a"},
			{ChannelID: "A", Upstream: "b"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	saveChannel := func(models []string) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"id": "A", "models": models})
		req := httptest.NewRequest(http.MethodPut, "/api/channels/A", strings.NewReader(string(raw)))
		req.SetPathValue("id", "A")
		rec := httptest.NewRecorder()
		s.saveChannel(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("保存渠道失败，状态码 %d: %s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	out := saveChannel([]string{"b"})
	gone, _ := out["removed_upstreams"].([]any)
	if len(gone) != 1 || gone[0] != "a" {
		t.Fatalf("应报告移除 a，得到 %v", out["removed_upstreams"])
	}
	refs, _ := out["refs"].([]any)
	if len(refs) != 2 {
		t.Fatalf("应报告 2 条引用（渠道模型 + 自定义路由），得到 %v", refs)
	}

	// 未确认前，模型和路由都必须原样保留。
	if _, err := st.GetModel("A/a"); err != nil {
		t.Fatalf("A/a 不应被自动删除: %v", err)
	}
	router, err := st.GetModel("router")
	if err != nil {
		t.Fatal(err)
	}
	if len(router.Routes) != 2 {
		t.Fatalf("自定义模型路由不应被自动清理，得到 %v", router.Routes)
	}

	// 孤立模型仍能正常启停和编辑，不能因为渠道列表变了就锁死。
	raw, _ := json.Marshal(map[string]any{"enabled": false})
	req := httptest.NewRequest(http.MethodPut, "/api/models/A/a", strings.NewReader(string(raw)))
	req.SetPathValue("id", "A/a")
	rec := httptest.NewRecorder()
	s.saveModel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("孤立渠道模型应仍可编辑，状态码 %d: %s", rec.Code, rec.Body.String())
	}
	orphan, _ := st.GetModel("A/a")
	if orphan.Enabled {
		t.Error("孤立模型的启停修改应生效")
	}

	// 自定义模型原样保存旧路由也应通过。
	raw, _ = json.Marshal(map[string]any{
		"id": "router", "type": "custom",
		"routes": []map[string]any{
			{"channel_id": "A", "upstream": "a"},
			{"channel_id": "A", "upstream": "b"},
		},
	})
	req = httptest.NewRequest(http.MethodPut, "/api/models/router", strings.NewReader(string(raw)))
	req.SetPathValue("id", "router")
	rec = httptest.NewRecorder()
	s.saveModel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("保留旧路由的自定义模型应可保存，状态码 %d: %s", rec.Code, rec.Body.String())
	}

	// 用户确认后清理引用；当前渠道仍声明的 b 不能被误删。
	raw, _ = json.Marshal(map[string]any{"upstreams": []string{"a", "b"}})
	req = httptest.NewRequest(http.MethodPost, "/api/channels/A/prune-refs", strings.NewReader(string(raw)))
	req.SetPathValue("id", "A")
	rec = httptest.NewRecorder()
	s.pruneChannelRefs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("清理引用失败，状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := st.GetModel("A/a"); err != store.ErrNotFound {
		t.Errorf("确认后 A/a 应被删除，得到 err=%v", err)
	}
	if _, err := st.GetModel("A/b"); err != nil {
		t.Errorf("当前渠道仍声明的 A/b 不应被删除: %v", err)
	}
	router, err = st.GetModel("router")
	if err != nil {
		t.Fatal(err)
	}
	if len(router.Routes) != 1 || router.Routes[0].Upstream != "b" {
		t.Errorf("确认后只应保留 b 路由，得到 %v", router.Routes)
	}
}

// 删除渠道只删渠道本身：模型管理里的渠道模型和自定义路由都必须保留，
// 引用该渠道的模型自然变成不可用，由用户自己决定是否清理。
func TestDeleteChannelKeepsModelRefs(t *testing.T) {
	s, st := newTestServer(t, "del1")

	for _, ch := range []store.Channel{
		{ID: "A", Name: "A", Type: store.ChannelOpenAI, BaseURL: "https://a.example.com", APIKey: "k", Models: []string{"a", "b"}, Enabled: true},
		{ID: "B", Name: "B", Type: store.ChannelOpenAI, BaseURL: "https://b.example.com", APIKey: "k", Models: []string{"b"}, Enabled: true},
	} {
		if err := st.SaveChannel(ch); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"A/a", "A/b", "B/b"} {
		chID, up, _ := strings.Cut(id, "/")
		if err := st.SaveModel(store.Model{
			ID: id, Type: store.ModelTypeChannel, ChannelID: chID, Upstream: up, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SaveModel(store.Model{
		ID: "router", Type: store.ModelTypeCustom, Enabled: true,
		Routes: []store.Route{
			{ChannelID: "A", Upstream: "a"},
			{ChannelID: "B", Upstream: "b"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/channels/A", nil)
	req.SetPathValue("id", "A")
	rec := httptest.NewRecorder()
	s.deleteChannel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("删除渠道失败，状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := st.GetChannel("A"); err != store.ErrNotFound {
		t.Error("渠道 A 应被删除")
	}
	for _, id := range []string{"A/a", "A/b", "B/b"} {
		if _, err := st.GetModel(id); err != nil {
			t.Errorf("模型 %s 不应随渠道删除: %v", id, err)
		}
	}
	router, err := st.GetModel("router")
	if err != nil {
		t.Fatal(err)
	}
	if len(router.Routes) != 2 {
		t.Errorf("自定义模型路由不应随渠道删除，得到 %v", router.Routes)
	}

	// 保留的模型仍能启停；自定义模型带着失效旧路由也能继续编辑。
	raw, _ := json.Marshal(map[string]any{"enabled": false})
	req = httptest.NewRequest(http.MethodPut, "/api/models/A/b", strings.NewReader(string(raw)))
	req.SetPathValue("id", "A/b")
	rec = httptest.NewRecorder()
	s.saveModel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("渠道删除后孤立模型应仍可编辑，状态码 %d: %s", rec.Code, rec.Body.String())
	}

	raw, _ = json.Marshal(map[string]any{
		"id": "router", "type": "custom", "enabled": true,
		"routes": []map[string]any{
			{"channel_id": "A", "upstream": "a"},
			{"channel_id": "B", "upstream": "b"},
		},
	})
	req = httptest.NewRequest(http.MethodPut, "/api/models/router", strings.NewReader(string(raw)))
	req.SetPathValue("id", "router")
	rec = httptest.NewRecorder()
	s.saveModel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("带失效旧路由的自定义模型应仍可保存，状态码 %d: %s", rec.Code, rec.Body.String())
	}

	// 指向已删除渠道的新路由也不再阻止保存，只会在状态里标出来。
	raw, _ = json.Marshal(map[string]any{
		"id": "router", "type": "custom", "enabled": true,
		"routes": []map[string]any{
			{"channel_id": "A", "upstream": "a"},
			{"channel_id": "B", "upstream": "b"},
			{"channel_id": "A", "upstream": "c"},
		},
	})
	req = httptest.NewRequest(http.MethodPut, "/api/models/router", strings.NewReader(string(raw)))
	req.SetPathValue("id", "router")
	rec = httptest.NewRecorder()
	s.saveModel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("指向已删除渠道的路由应允许保存，状态码 %d: %s", rec.Code, rec.Body.String())
	}
	router, err = st.GetModel("router")
	if err != nil {
		t.Fatal(err)
	}
	if len(router.Routes) != 3 {
		t.Errorf("新路由应被保存，得到 %v", router.Routes)
	}

	// 渠道 A 的模型变为不可用；还有 B 路由的自定义模型仍然可用。
	req = httptest.NewRequest(http.MethodGet, "/api/models", nil)
	rec = httptest.NewRecorder()
	s.listModels(rec, req)
	var views []modelView
	if err := json.Unmarshal(rec.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		switch v.ID {
		case "A/a":
			if v.ChannelReady {
				t.Error("渠道删除后 A/a 应显示为不可用")
			}
			if v.Status != statusChannelMissing {
				t.Errorf("A/a 状态应为 %s，得到 %s", statusChannelMissing, v.Status)
			}
		case "router":
			if !v.ChannelReady {
				t.Error("router 还有可用路由，不应整体不可用")
			}
			if v.Status != statusOK {
				t.Errorf("router 状态应为 %s，得到 %s", statusOK, v.Status)
			}
			for _, r := range v.Routes {
				switch r.ModelID {
				case "A/a", "A/c":
					if r.Status != statusChannelMissing {
						t.Errorf("%s 路由状态应为 %s，得到 %s", r.ModelID, statusChannelMissing, r.Status)
					}
				case "B/b":
					if r.Status != statusOK {
						t.Errorf("%s 路由状态应为 %s，得到 %s", r.ModelID, statusOK, r.Status)
					}
				}
			}
		}
	}
}

// 删除渠道时确认「同时移除模型」后，才清理渠道模型与自定义路由。
func TestDeleteChannelWithRefs(t *testing.T) {
	s, st := newTestServer(t, "del2")

	if err := st.SaveChannel(store.Channel{
		ID: "A", Name: "A", Type: store.ChannelOpenAI,
		BaseURL: "https://a.example.com", APIKey: "k",
		Models: []string{"a", "b"}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	for _, up := range []string{"a", "b"} {
		if err := st.SaveModel(store.Model{
			ID: "A/" + up, Type: store.ModelTypeChannel, ChannelID: "A", Upstream: up, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SaveModel(store.Model{
		ID: "router", Type: store.ModelTypeCustom, Enabled: true,
		Routes: []store.Route{{ChannelID: "A", Upstream: "a"}},
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/channels/A/refs", nil)
	req.SetPathValue("id", "A")
	rec := httptest.NewRecorder()
	s.listChannelRefs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("读取引用失败，状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var refsOut struct {
		Refs []channelRefView `json:"refs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &refsOut); err != nil {
		t.Fatal(err)
	}
	if len(refsOut.Refs) != 3 {
		t.Fatalf("应有 3 条引用（2 个渠道模型 + 1 条路由），得到 %+v", refsOut.Refs)
	}

	req = httptest.NewRequest(http.MethodDelete, "/api/channels/A?remove_refs=1", nil)
	req.SetPathValue("id", "A")
	rec = httptest.NewRecorder()
	s.deleteChannel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("删除渠道失败，状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Removed []string `json:"removed_models"`
		Updated []string `json:"updated_models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Removed) != 2 {
		t.Errorf("应移除 2 个渠道模型，得到 %v", out.Removed)
	}
	if len(out.Updated) != 1 || out.Updated[0] != "router" {
		t.Errorf("应清理 router 的路由，得到 %v", out.Updated)
	}
	if _, err := st.GetChannel("A"); err != store.ErrNotFound {
		t.Error("渠道 A 应被删除")
	}
	if _, err := st.GetModel("A/a"); err != store.ErrNotFound {
		t.Error("确认后 A/a 应被删除")
	}
	router, err := st.GetModel("router")
	if err != nil {
		t.Fatal(err)
	}
	if len(router.Routes) != 0 {
		t.Errorf("router 的 A 路由应被清理，得到 %v", router.Routes)
	}
}

// 启停等部分更新只能改 enabled，不能把路由、参数、描述等已有配置清空。
func TestModelPartialUpdateKeepsConfig(t *testing.T) {
	s, st := newTestServer(t, "partial1")
	if err := st.SaveChannel(store.Channel{
		ID: "A", Name: "A", Type: store.ChannelOpenAI,
		BaseURL: "https://a.example.com", APIKey: "k", Models: []string{"a"}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	ctx := 128000
	tool := true
	if err := st.SaveModel(store.Model{
		ID: "A/a", Type: store.ModelTypeChannel, ChannelID: "A", Upstream: "a", Enabled: true,
		DisplayName: "A 模型", Description: "渠道模型描述", Tags: []string{"tag-a"},
		Caps: store.Caps{ContextLength: &ctx, ToolCalling: &tool}, Timeout: 45,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(store.Model{
		ID: "router", Type: store.ModelTypeCustom, Enabled: true,
		Routes:      []store.Route{{ChannelID: "A", Upstream: "a"}},
		DisplayName: "路由模型", Description: "自定义描述", Tags: []string{"tag-b"},
		Caps:     store.Caps{MaxOutput: &ctx},
		Affinity: true, CooldownSec: intp(120), CooldownReset: true, Timeout: 60,
		ForceStream: boolp(true),
	}); err != nil {
		t.Fatal(err)
	}

	put := func(id string, body map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, "/api/models/"+id, strings.NewReader(string(raw)))
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		s.saveModel(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 部分更新失败，状态码 %d: %s", id, rec.Code, rec.Body.String())
		}
	}

	// 只提交 enabled：渠道模型的描述、标签、能力参数都要保留。
	put("A/a", map[string]any{"enabled": false})
	chModel, err := st.GetModel("A/a")
	if err != nil {
		t.Fatal(err)
	}
	if chModel.Enabled {
		t.Error("渠道模型应已禁用")
	}
	if chModel.DisplayName != "A 模型" || chModel.Description != "渠道模型描述" || len(chModel.Tags) != 1 {
		t.Errorf("渠道模型的展示信息被清空: %+v", chModel)
	}
	if chModel.Caps.ContextLength == nil || *chModel.Caps.ContextLength != ctx {
		t.Errorf("渠道模型的能力参数被清空: %+v", chModel.Caps)
	}
	if chModel.Timeout != 45 {
		t.Errorf("渠道模型的超时时间被清空: %+v", chModel)
	}

	// 只提交 enabled：自定义模型的路由、调度、描述都要保留。
	put("router", map[string]any{"enabled": false})
	m, err := st.GetModel("router")
	if err != nil {
		t.Fatal(err)
	}
	if m.Enabled {
		t.Error("自定义模型应已禁用")
	}
	if len(m.Routes) != 1 || m.Routes[0].ChannelID != "A" || m.Routes[0].Upstream != "a" {
		t.Errorf("自定义模型路由被清空: %+v", m.Routes)
	}
	if m.DisplayName != "路由模型" || m.Description != "自定义描述" || len(m.Tags) != 1 {
		t.Errorf("自定义模型的配置被清空: %+v", m)
	}
	if !m.Affinity || m.CooldownSec == nil || *m.CooldownSec != 120 || !m.CooldownReset {
		t.Errorf("自定义模型的调度配置被清空: %+v", m)
	}
	if m.Caps.MaxOutput == nil || *m.Caps.MaxOutput != ctx {
		t.Errorf("自定义模型的能力参数被清空: %+v", m.Caps)
	}
	if m.Timeout != 60 {
		t.Errorf("自定义模型的超时时间被清空: %+v", m)
	}
	if !m.ForceStreamOn() {
		t.Errorf("自定义模型的强制流式开关被清空: %+v", m)
	}

	// 显式提交空值仍然可以清空，保证编辑表单能正常保存。
	put("router", map[string]any{
		"description": "", "tags": []string{}, "caps": map[string]any{}, "routes": []map[string]any{},
		"affinity": false, "cooldown_sec": 0, "cooldown_reset": false, "timeout": 0,
		"force_stream": false,
	})
	m, err = st.GetModel("router")
	if err != nil {
		t.Fatal(err)
	}
	if m.Description != "" || len(m.Tags) != 0 || len(m.Routes) != 0 {
		t.Errorf("显式空值应清空配置: %+v", m)
	}
	if m.Caps.ContextLength != nil || m.Caps.MaxOutput != nil {
		t.Errorf("显式空 caps 应清空能力参数: %+v", m.Caps)
	}
	if m.Affinity || m.CooldownSec == nil || *m.CooldownSec != 0 || m.CooldownReset {
		t.Errorf("显式空值应清空调度配置: %+v", m)
	}
	if m.Timeout != 0 {
		t.Errorf("显式 timeout=0 应恢复默认: %+v", m)
	}
	if m.ForceStream == nil || *m.ForceStream {
		t.Errorf("显式 force_stream=false 应关闭开关: %+v", m)
	}
}

// 清除冷却支持按模型、按渠道缩小范围；不传参数时保持原来的全局清空。
func TestClearCooldownsScoped(t *testing.T) {
	s, st := newTestServer(t, "clear-cooldowns")
	relay.ClearAllCooldowns()
	defer relay.ClearAllCooldowns()
	now := time.Now().UnixMilli()
	if err := st.SaveModel(store.Model{
		ID: "CM", Type: store.ModelTypeCustom,
		Routes:  []store.Route{{ChannelID: "CH-A", Upstream: "x"}, {ChannelID: "CH-B", Upstream: "y"}},
		Enabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	call := func(query string, body string) (int, int) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/models/clear-cooldowns"+query, rd)
		s.clearModelCooldowns(rec, req)
		var out struct {
			Cleared int `json:"cleared"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.Cleared
	}

	relay.MarkFailure("CH-A", "x")
	relay.MarkFailure("CH-B", "y")
	if code, n := call("?model_id=CM", ""); code != http.StatusOK || n != 2 {
		t.Fatalf("按模型清冷却应清 2 条，得到 %d %d", code, n)
	}
	// 多选：body 里不存在的模型直接忽略
	relay.MarkFailure("CH-A", "x")
	relay.MarkFailure("CH-B", "y")
	if code, n := call("", `{"model_ids":["CM","missing"]}`); code != http.StatusOK || n != 2 {
		t.Fatalf("按模型批量清冷却应清 2 条，得到 %d %d", code, n)
	}
	relay.MarkFailure("CH-A", "x")
	if code, n := call("?channel_id=CH-A", ""); code != http.StatusOK || n != 1 {
		t.Fatalf("按渠道清冷却应清 1 条，得到 %d %d", code, n)
	}
	if code, _ := call("?model_id=missing", ""); code != http.StatusNotFound {
		t.Fatalf("模型不存在应返回 404，得到 %d", code)
	}
	relay.MarkFailure("CH-A", "x")
	if code, n := call("", ""); code != http.StatusOK || n != 1 {
		t.Fatalf("不传参数应清空全部冷却，得到 %d %d", code, n)
	}
}

// 模型状态要能区分：可用 / 渠道已禁用 / 渠道模型不存在 / 不可用 / 已禁用。
func TestModelStatusDetails(t *testing.T) {
	s, st := newTestServer(t, "status1")

	for _, ch := range []store.Channel{
		{ID: "A", Name: "A", Type: store.ChannelOpenAI, BaseURL: "https://a.example.com", APIKey: "k", Models: []string{"a"}, Enabled: true},
		{ID: "C", Name: "C", Type: store.ChannelOpenAI, BaseURL: "https://c.example.com", APIKey: "k", Models: []string{"c"}, Enabled: false},
		{ID: "D", Name: "D", Type: store.ChannelOpenAI, BaseURL: "https://d.example.com", APIKey: "k", Models: []string{}, Enabled: true},
	} {
		if err := st.SaveChannel(ch); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []store.Model{
		{ID: "A/a", Type: store.ModelTypeChannel, ChannelID: "A", Upstream: "a", Enabled: true},
		{ID: "C/c", Type: store.ModelTypeChannel, ChannelID: "C", Upstream: "c", Enabled: true},
		{ID: "D/x", Type: store.ModelTypeChannel, ChannelID: "D", Upstream: "x", Enabled: true},
		{ID: "missing/z", Type: store.ModelTypeChannel, ChannelID: "missing", Upstream: "z", Enabled: true},
		{
			ID: "mixed", Type: store.ModelTypeCustom, Enabled: true,
			Routes: []store.Route{
				{ChannelID: "A", Upstream: "a"},
				{ChannelID: "C", Upstream: "c"},
				{ChannelID: "D", Upstream: "x"},
				{ChannelID: "missing", Upstream: "z"},
			},
		},
		{
			ID: "bad", Type: store.ModelTypeCustom, Enabled: true,
			Routes: []store.Route{
				{ChannelID: "C", Upstream: "c"},
				{ChannelID: "D", Upstream: "x"},
				{ChannelID: "missing", Upstream: "z"},
			},
		},
		{ID: "empty", Type: store.ModelTypeCustom, Enabled: true},
		{ID: "off", Type: store.ModelTypeCustom, Enabled: false, Routes: []store.Route{{ChannelID: "A", Upstream: "a"}}},
	} {
		if err := st.SaveModel(m); err != nil {
			t.Fatal(err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/models", nil)
	rec := httptest.NewRecorder()
	s.listModels(rec, req)
	var views []modelView
	if err := json.Unmarshal(rec.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	byID := map[string]modelView{}
	for _, v := range views {
		byID[v.ID] = v
	}

	want := map[string]string{
		"A/a":       statusOK,
		"C/c":       statusChannelDisabled,
		"D/x":       statusModelMissing,
		"missing/z": statusChannelMissing,
		"mixed":     statusOK,
		"bad":       statusUnavailable,
		"empty":     statusNoRoutes,
		"off":       statusDisabled,
	}
	for id, status := range want {
		if got := byID[id].Status; got != status {
			t.Errorf("%s 状态应为 %s，得到 %s", id, status, got)
		}
	}
	routeWant := map[string]string{
		"A/a":       statusOK,
		"C/c":       statusChannelDisabled,
		"D/x":       statusModelMissing,
		"missing/z": statusChannelMissing,
	}
	for _, r := range byID["mixed"].Routes {
		if got, ok := routeWant[r.ModelID]; ok && r.Status != got {
			t.Errorf("mixed 的路由 %s 状态应为 %s，得到 %s", r.ModelID, got, r.Status)
		}
	}
}

// 模型管理里的「测试」按钮不受禁用状态限制：已禁用的模型/渠道也要能验证上游。
func TestModelTestIgnoresDisabledState(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],`+
			`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer up.Close()

	s, st := newTestServer(t, "modeltest")
	if err := st.SaveChannel(store.Channel{
		ID: "off", Name: "停用线路", Type: store.ChannelOpenAI, BaseURL: up.URL, APIKey: "k",
		Models: []string{"m"}, Enabled: false,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(store.Model{
		ID: "off/m", Type: store.ModelTypeChannel, ChannelID: "off", Upstream: "m", Enabled: false,
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/models/test", strings.NewReader(`{"id":"off/m"}`))
	rec := httptest.NewRecorder()
	s.testModel(rec, req)

	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应解析失败: %v: %s", err, rec.Body.String())
	}
	if out["ok"] != true {
		t.Fatalf("已禁用的模型也应能测试，得到 %v", out)
	}
	if out["content"] != "ok" {
		t.Errorf("应返回上游正文，得到 %v", out["content"])
	}
}

func TestDiscoverRequiresBaseURL(t *testing.T) {
	s, _ := newTestServer(t, "u2")

	// 只填了密钥、没填地址：必须报错，而不是拿默认地址去试
	code, out := callDiscover(t, s, map[string]any{"id": "A", "type": "openai", "api_key": "sk-x"})
	if code != http.StatusBadRequest {
		t.Errorf("缺少接口地址时应返回 400，得到 %d (%v)", code, out)
	}
	// 地址没有协议头同样拒绝
	code, _ = callDiscover(t, s, map[string]any{
		"id": "A", "type": "openai", "base_url": "api.openai.com", "api_key": "sk-x",
	})
	if code != http.StatusBadRequest {
		t.Errorf("地址缺少协议头时应返回 400，得到 %d", code)
	}
}

// 渠道没有接口地址时，转发必须明确报错，不能偷偷打到官方 API。
func TestRelayRefusesChannelWithoutBaseURL(t *testing.T) {
	s, st := newTestServer(t, "u3")
	if err := st.SaveChannel(store.Channel{
		ID: "A", Type: store.ChannelOpenAI, APIKey: "k", Models: []string{"a"}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(store.Model{
		ID: "A/a", Type: store.ModelTypeChannel, ChannelID: "A", Upstream: "a", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	body := `{"model":"A/a","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	res := s.relay.Do(req.Context(), rec, &relay.Request{
		Path: "/v1/chat/completions", Method: http.MethodPost,
		Header: http.Header{}, Body: []byte(body),
		JSON: map[string]any{"model": "A/a"},
	})

	if rec.Code == http.StatusOK {
		t.Fatal("没有接口地址的渠道不应转发成功")
	}
	// 内部配置错误只进日志，对外只给笼统的不可用提示。
	if !strings.Contains(rec.Body.String(), "暂不可用") {
		t.Errorf("应给出笼统错误，实际响应：%s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "没有配置接口地址") {
		t.Errorf("不应把内部配置错误回给调用方：%s", rec.Body.String())
	}
	if !strings.Contains(res.Err, "没有配置接口地址") {
		t.Errorf("日志应保留内部原因，实际：%q", res.Err)
	}
	if !strings.Contains(res.ClientErr, "暂不可用") {
		t.Errorf("日志应记录对外返回，实际：%q", res.ClientErr)
	}
}

// 自定义请求体必须原样透传到上游：网关只改写模型名，不能丢掉用户额外加的字段。
func TestChatRawBodyPassesThrough(t *testing.T) {
	s, st := newTestServer(t, "chat-raw")
	var got map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer up.Close()

	now := time.Now().UnixMilli()
	if err := st.SaveChannel(store.Channel{
		ID: "A", Type: store.ChannelOpenAI, BaseURL: up.URL,
		Models: []string{"a"}, Enabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(store.Model{
		ID: "A/a", Type: store.ModelTypeChannel, ChannelID: "A", Upstream: "a",
		Enabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	raw, _ := json.Marshal(map[string]any{"raw": map[string]any{
		"model":           "A/a",
		"messages":        []any{map[string]any{"role": "user", "content": "hi"}},
		"stream":          false,
		"response_format": map[string]any{"type": "json_object"},
		"custom_flag":     "x",
	}})
	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(string(raw)))
	rec := httptest.NewRecorder()
	s.chat(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	if got["model"] != "a" {
		t.Errorf("模型名应被改写成上游模型，得到 %v", got["model"])
	}
	if got["custom_flag"] != "x" {
		t.Errorf("自定义字段应透传，得到 %v", got["custom_flag"])
	}
	if rf, ok := got["response_format"].(map[string]any); !ok || rf["type"] != "json_object" {
		t.Errorf("response_format 应透传，得到 %v", got["response_format"])
	}
}

// 在线聊天的采样参数要按开关原样转发：包括 0 值，也不能给没传的参数补默认值。
func TestChatPassesSamplingParameters(t *testing.T) {
	s, st := newTestServer(t, "chat-params")
	var got map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer up.Close()

	now := time.Now().UnixMilli()
	if err := st.SaveChannel(store.Channel{
		ID: "A", Type: store.ChannelOpenAI, BaseURL: up.URL,
		Models: []string{"a"}, Enabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(store.Model{
		ID: "A/a", Type: store.ModelTypeChannel, ChannelID: "A", Upstream: "a",
		Enabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	body := `{"model":"A/a","messages":[{"role":"user","content":"hi"}],"stream":false,` +
		`"temperature":0,"top_p":0.5,"frequency_penalty":-1.5,"presence_penalty":0.3,"max_tokens":128,"seed":42}`
	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.chat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	want := map[string]float64{
		"temperature": 0, "top_p": 0.5, "frequency_penalty": -1.5,
		"presence_penalty": 0.3, "max_tokens": 128, "seed": 42,
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s 应为 %v，得到 %v", key, value, got[key])
		}
	}

	// 只传部分参数时，其余参数不能凭空出现
	body = `{"model":"A/a","messages":[{"role":"user","content":"hi"}],"stream":false,"top_p":0.5}`
	req = httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	rec = httptest.NewRecorder()
	s.chat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	for _, key := range []string{"temperature", "frequency_penalty", "presence_penalty", "max_tokens", "seed"} {
		if _, ok := got[key]; ok {
			t.Errorf("未传的 %s 不应出现在请求体里，得到 %v", key, got[key])
		}
	}
}

func TestChatRawBodyRequiresModel(t *testing.T) {
	s, _ := newTestServer(t, "chat-raw-model")
	raw := `{"raw":{"messages":[{"role":"user","content":"hi"}]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(raw))
	rec := httptest.NewRecorder()
	s.chat(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("缺少 model 的自定义请求体应返回 400，得到 %d", rec.Code)
	}
}

// ---------- 输出速度 ----------

func TestTokensPerSecond(t *testing.T) {
	cases := []struct {
		name     string
		log      store.Log
		genMs    int64
		upstream bool
		want     float64
	}{
		{"没有输出 token", store.Log{CompletionTokens: 0, LatencyMs: 1000, FirstByteMs: 100}, 0, true, 0},
		{"按实测生成窗口计算", store.Log{CompletionTokens: 100, LatencyMs: 5000, FirstByteMs: 1000}, 2000, true, 50},
		// 没有实测窗口（上游一次写完、或整段在同一毫秒内写完）：不能退回
		// 「总耗时 - 首字」当分母，那段时间里混着收尾，会算出几千 t/s 的假速度
		{"没有实测窗口不算速度", store.Log{CompletionTokens: 100, LatencyMs: 5000, FirstByteMs: 1000}, 0, true, 0},
		{"耗时为 0 不除零", store.Log{CompletionTokens: 10, LatencyMs: 0}, 0, true, 0},
		// 没有按流式请求上游：上游一次性返回完整 JSON，没有生成窗口，不展示速度
		{"非流式请求上游不算速度", store.Log{CompletionTokens: 100, LatencyMs: 5000, FirstByteMs: 1000}, 0, false, 0},
		// 客户端要非流式、网关按流式收完再返回：上游确实是流式吐的，速度照样算
		{"客户端非流式但流式请求了上游", store.Log{CompletionTokens: 100, LatencyMs: 5000, FirstByteMs: 1000}, 2000, true, 50},
		// 上游一次性吐完：首块到末块只差几毫秒，速度没有意义
		{"一次性吐完不算速度", store.Log{CompletionTokens: 800, LatencyMs: 3, FirstByteMs: 3}, 1, true, 0},
		{"输出窗口过短不算速度", store.Log{CompletionTokens: 800, LatencyMs: 4000, FirstByteMs: 1000}, 20, true, 0},
	}
	for _, c := range cases {
		got := tokensPerSecond(c.log, c.genMs, c.upstream)
		if got != c.want {
			t.Errorf("%s: tokensPerSecond = %v，期望 %v", c.name, got, c.want)
		}
	}
}

// 日志里的「流式」标记与输出速度都以真实响应为准：
// 上游一次性吐完不给速度，调用方要流式但上游回 JSON 时不标流式。
func TestLogStreamFlagFollowsRealResponse(t *testing.T) {
	sseChunk := `data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"字"}}]}` + "\n\n"
	sseUsage := `data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":10,"completion_tokens":50,"total_tokens":60}}` + "\n\n"

	cases := []struct {
		name string
		// reqStream 是客户端请求体里的 stream；forceStream 是模型上的「强制流式请求」。
		reqStream   bool
		forceStream bool
		upstream    http.HandlerFunc
		// wantSSE 是日志里的「流式」徽章，只看客户端请求；wantTps 看上游是不是流式。
		wantSSE bool
		wantTps bool
		// minTailMs 要求「总耗时 - 首字」至少有这么长，用来证明这段时间
		// 全在首字之后，没有被当成生成窗口
		minTailMs int64
	}{
		{
			// 真正的流式：分块之间有间隔，速度有意义
			name: "slow-sse",
			upstream: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				for i := 0; i < 10; i++ {
					io.WriteString(w, sseChunk)
					if fl, ok := w.(http.Flusher); ok {
						fl.Flush()
					}
					time.Sleep(20 * time.Millisecond)
				}
				io.WriteString(w, sseUsage)
				io.WriteString(w, "data: [DONE]\n\n")
			},
			reqStream: true, wantSSE: true, wantTps: true,
		},
		{
			// 上游把整段 SSE 一次性吐完：首块到末块只差几毫秒，不给速度
			name: "burst-sse",
			upstream: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				for i := 0; i < 10; i++ {
					io.WriteString(w, sseChunk)
				}
				io.WriteString(w, sseUsage)
				io.WriteString(w, "data: [DONE]\n\n")
			},
			reqStream: true, wantSSE: true, wantTps: false,
		},
		{
			// 内容一次性吐完，之后连接空转 250ms 才关（上游常见：发完
			// [DONE] 不急着断）。日志里「总耗时 - 首字」看着有 250ms，
			// 但那全是收尾，不能当生成窗口算出几千 t/s。
			name: "burst-then-idle-tail",
			upstream: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				for i := 0; i < 10; i++ {
					io.WriteString(w, sseChunk)
				}
				io.WriteString(w, sseUsage)
				io.WriteString(w, "data: [DONE]\n\n")
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				time.Sleep(250 * time.Millisecond)
			},
			reqStream: true, wantSSE: true, wantTps: false, minTailMs: 200,
		},
		{
			// 调用方要流式、上游回完整 JSON：徽章照旧标「流式」（客户端要的就是流式），
			// 但上游没有按流式吐内容，没有生成窗口，不算速度
			name: "json-for-stream-request",
			upstream: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],`+
					`"usage":{"prompt_tokens":10,"completion_tokens":50,"total_tokens":60}}`)
			},
			reqStream: true, wantSSE: true, wantTps: false,
		},
		{
			// 客户端要非流式、模型开了强制流式：徽章不标「流式」，
			// 但上游确实是流式吐的，速度照算
			name:        "force-stream-nonstream-client",
			forceStream: true,
			upstream: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				for i := 0; i < 10; i++ {
					io.WriteString(w, sseChunk)
					if fl, ok := w.(http.Flusher); ok {
						fl.Flush()
					}
					time.Sleep(20 * time.Millisecond)
				}
				io.WriteString(w, sseUsage)
				io.WriteString(w, "data: [DONE]\n\n")
			},
			wantSSE: false, wantTps: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			up := httptest.NewServer(c.upstream)
			defer up.Close()

			s, st := newTestServer(t, "streamflag-"+c.name)
			if err := st.SaveChannel(store.Channel{
				ID: "A", Type: store.ChannelOpenAI, BaseURL: up.URL, APIKey: "k",
				Models: []string{"a"}, Enabled: true,
			}); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveModel(store.Model{
				ID: "A/a", Type: store.ModelTypeChannel, ChannelID: "A", Upstream: "a", Enabled: true,
				ForceStream: boolp(c.forceStream),
			}); err != nil {
				t.Fatal(err)
			}
			key, err := s.EnsureDefaultToken()
			if err != nil {
				t.Fatal(err)
			}
			gw := httptest.NewServer(s.Handler())
			defer gw.Close()

			body := `{"model":"A/a","messages":[{"role":"user","content":"hi"}]}`
			if c.reqStream {
				body = `{"model":"A/a","stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()

			logs, _, err := st.QueryLogs(store.LogFilter{})
			if err != nil {
				t.Fatal(err)
			}
			if len(logs) != 1 {
				t.Fatalf("应写入 1 条日志，得到 %d", len(logs))
			}
			l := logs[0]
			if l.Stream != c.wantSSE {
				t.Errorf("「流式」徽章应为 %v，得到 %v", c.wantSSE, l.Stream)
			}
			if c.wantTps {
				if l.TokensPerSec <= 0 || l.TokensPerSec > 2000 {
					t.Errorf("速度应在合理范围，得到 %v", l.TokensPerSec)
				}
			} else if l.TokensPerSec != 0 {
				t.Errorf("不应记录速度，得到 %v", l.TokensPerSec)
			}
			if c.minTailMs > 0 {
				if gap := l.LatencyMs - l.FirstByteMs; gap < c.minTailMs {
					t.Errorf("首字到结束应有 >=%dms 的收尾空转，得到 %dms", c.minTailMs, gap)
				}
			}
		})
	}
}

// 平均速度只统计有首字、总耗时和速度的记录，并分别求平均。
func TestSumBucketsSpeed(t *testing.T) {
	got := sumBuckets([]store.Bucket{
		{Requests: 10, Errors: 1, SpeedCount: 2, SpeedSum: 30, SpeedLatencySum: 300, SpeedFirstByteSum: 100},
		{Requests: 5, SpeedCount: 2, SpeedSum: 10, SpeedLatencySum: 500, SpeedFirstByteSum: 300},
	})
	if got.SpeedSamples != 4 {
		t.Errorf("样本数应为 4，得到 %d", got.SpeedSamples)
	}
	if got.AvgSpeed != 10 {
		t.Errorf("平均速度应为 10，得到 %v", got.AvgSpeed)
	}
	if got.AvgSpeedLatency != 200 {
		t.Errorf("平均总耗时应为 200，得到 %v", got.AvgSpeedLatency)
	}
	if got.AvgFirstByte != 100 {
		t.Errorf("平均首字应为 100，得到 %v", got.AvgFirstByte)
	}

	empty := sumBuckets(nil)
	if empty.SpeedSamples != 0 || empty.AvgSpeed != 0 || empty.AvgFirstByte != 0 || empty.AvgSpeedLatency != 0 {
		t.Errorf("没有样本时平均速度应为 0，得到 %+v", empty)
	}
}

// 数据看板的平均速度只统计有首字、总耗时和速度的流式记录。
func TestStatsOverviewAverageSpeed(t *testing.T) {
	s, _ := newTestServer(t, "stats-speed")
	tok := store.Token{ID: "tk", Name: "测试"}

	// 流式请求上游、有实测生成窗口：计入平均速度（100 / 2000 ms）
	s.record(tok, &relay.Request{Path: "/v1/chat/completions", Stream: true}, &relay.Result{
		ModelID: "m", StatusCode: http.StatusOK, Stream: true, StreamGen: true, GenMs: 2000,
		Usage:     upstream.Usage{CompletionTokens: 100, TotalTokens: 100},
		LatencyMs: 2000, FirstByteMs: 500,
	})
	// 上游没按流式返回（一次性 JSON）：没有生成窗口，不计入
	s.record(tok, &relay.Request{Path: "/v1/chat/completions"}, &relay.Result{
		ModelID: "m", StatusCode: http.StatusOK,
		Usage:     upstream.Usage{CompletionTokens: 100, TotalTokens: 100},
		LatencyMs: 1000,
	})
	// 客户端要非流式、网关按流式请求上游：生成过程有速度，同样计入（100 / 600 ms）
	s.record(tok, &relay.Request{Path: "/v1/chat/completions"}, &relay.Result{
		ModelID: "m", StatusCode: http.StatusOK, StreamGen: true, GenMs: 600,
		Usage:     upstream.Usage{CompletionTokens: 100, TotalTokens: 100},
		LatencyMs: 1500, FirstByteMs: 600,
	})
	// 上游一次性吐完：有首字、有总耗时，但没有实测窗口（GenMs 为 0），不计入
	s.record(tok, &relay.Request{Path: "/v1/chat/completions", Stream: true}, &relay.Result{
		ModelID: "m", StatusCode: http.StatusOK, Stream: true, StreamGen: true,
		Usage:     upstream.Usage{CompletionTokens: 100, TotalTokens: 100},
		LatencyMs: 1000, FirstByteMs: 500,
	})

	rec := httptest.NewRecorder()
	s.statsOverview(rec, httptest.NewRequest(http.MethodGet, "/api/stats/overview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var current map[string]any
	if err := json.Unmarshal(out["current"], &current); err != nil {
		t.Fatal(err)
	}
	if got := current["speed_samples"].(float64); got != 2 {
		t.Errorf("速度样本数应为 2，得到 %v", got)
	}
	wantSpeed := (1000.0/20 + 1000.0/6) / 2
	if got := current["avg_speed"].(float64); math.Abs(got-wantSpeed) > 0.001 {
		t.Errorf("平均速度应为 %.4f，得到 %v", wantSpeed, got)
	}
	if got := current["avg_first_byte"].(float64); got != 550 {
		t.Errorf("平均首字应为 550，得到 %v", got)
	}
	if got := current["avg_speed_latency"].(float64); got != 1750 {
		t.Errorf("平均总耗时应为 1750，得到 %v", got)
	}
}

// 顶部统计按自然日 / 周 / 月划分，并对比上一周期的同期区间。
func TestStatsOverviewRangeComparison(t *testing.T) {
	now := time.Now().In(dashboardLocation)
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	weekStart := startOfWeek(now)

	cases := []struct {
		key        string
		previousAt time.Time
	}{
		{"today", todayStart.AddDate(0, 0, -1)},
		{"week", weekStart.AddDate(0, 0, -7)},
		{"month", time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, now.Location())},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			s, _ := newTestServer(t, "stats-range-"+tc.key)
			_ = s.store.RecordStat(store.Log{Time: now.UnixMilli(), StatusCode: 200, TotalTokens: 10})
			_ = s.store.RecordStat(store.Log{Time: tc.previousAt.UnixMilli(), StatusCode: 200, TotalTokens: 5})

			rec := httptest.NewRecorder()
			s.statsOverview(rec, httptest.NewRequest(http.MethodGet, "/api/stats/overview?range="+tc.key, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
			}
			var out struct {
				Range    string         `json:"range"`
				Current  map[string]any `json:"current"`
				Previous map[string]any `json:"previous"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if out.Range != tc.key {
				t.Errorf("区间应为 %s，得到 %s", tc.key, out.Range)
			}
			if got := out.Current["requests"].(float64); got != 1 {
				t.Errorf("当前区间应有 1 次请求，得到 %v", got)
			}
			if got := out.Previous["requests"].(float64); got != 1 {
				t.Errorf("上一周期同期应有 1 次请求，得到 %v", got)
			}
		})
	}
}

// 看板区间固定按北京时间，即使调用方传入其他时区。
func TestParseStatRangeUsesBeijingTime(t *testing.T) {
	now := time.Date(2026, 10, 19, 17, 0, 0, 0, time.UTC) // 北京时间 10-20 01:00
	rng := parseStatRange("today", now)
	wantStart := time.Date(2026, 10, 20, 0, 0, 0, 0, dashboardLocation).UnixMilli()
	if rng.Start.UnixMilli() != wantStart {
		t.Errorf("今天应从北京时间 0 点开始，得到 %s", rng.Start)
	}
	if want := time.Date(2026, 10, 19, 0, 0, 0, 0, dashboardLocation).UnixMilli(); rng.PrevStart.UnixMilli() != want {
		t.Errorf("昨天应从北京时间 0 点开始，得到 %s", rng.PrevStart)
	}
}

// 时间序列按今天的小时、本周/本月的自然日聚合。
func TestStatsSeriesRangeBuckets(t *testing.T) {
	s, _ := newTestServer(t, "stats-series-range")
	now := time.Now().In(dashboardLocation)
	_ = s.store.RecordStat(store.Log{Time: now.UnixMilli(), StatusCode: 200, TotalTokens: 10})

	call := func(key string) (int64, []struct {
		Time     int64 `json:"time"`
		Requests int64 `json:"requests"`
	}) {
		rec := httptest.NewRecorder()
		s.statsSeries(rec, httptest.NewRequest(http.MethodGet, "/api/stats/series?range="+key, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
		}
		var out struct {
			StepMs int64 `json:"step_ms"`
			Points []struct {
				Time     int64 `json:"time"`
				Requests int64 `json:"requests"`
			} `json:"points"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.StepMs, out.Points
	}

	if step, points := call("today"); step != 3600000 {
		t.Errorf("今天应按小时聚合，得到 step_ms=%d", step)
	} else if len(points) != now.Hour()+1 {
		t.Errorf("今天应有 %d 个小时点，得到 %d", now.Hour()+1, len(points))
	} else if points[len(points)-1].Requests != 1 {
		t.Errorf("最后一个小时点应包含当前请求，得到 %d", points[len(points)-1].Requests)
	}

	if step, points := call("week"); step != 86400000 {
		t.Errorf("本周应按天聚合，得到 step_ms=%d", step)
	} else if want := (int(now.Weekday())+6)%7 + 1; len(points) != want {
		t.Errorf("本周应有 %d 个天点，得到 %d", want, len(points))
	}

	if step, points := call("month"); step != 86400000 {
		t.Errorf("本月应按天聚合，得到 step_ms=%d", step)
	} else if len(points) != now.Day() {
		t.Errorf("本月应有 %d 个天点，得到 %d", now.Day(), len(points))
	}
}

// 看板「全部」区间从最早一条统计记录开始累计，且没有上一周期可对比。
func TestStatsRangeAllStartsFromEarliestRecord(t *testing.T) {
	s, _ := newTestServer(t, "stats-range-all")
	now := time.Now().In(dashboardLocation)
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	oldDay := todayStart.AddDate(0, 0, -40)
	_ = s.store.RecordStat(store.Log{Time: oldDay.Add(3 * time.Hour).UnixMilli(), StatusCode: 200, TotalTokens: 10})
	_ = s.store.RecordStat(store.Log{Time: now.UnixMilli(), StatusCode: 200, TotalTokens: 5})

	rec := httptest.NewRecorder()
	s.statsOverview(rec, httptest.NewRequest(http.MethodGet, "/api/stats/overview?range=all", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Range    string         `json:"range"`
		Start    int64          `json:"start"`
		Current  map[string]any `json:"current"`
		Previous map[string]any `json:"previous"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Range != "all" {
		t.Errorf("区间应为 all，得到 %s", out.Range)
	}
	if out.Start != oldDay.UnixMilli() {
		t.Errorf("累计起点应为最早记录所在自然日，得到 %d", out.Start)
	}
	if got := out.Current["requests"].(float64); got != 2 {
		t.Errorf("累计应有 2 次请求，得到 %v", got)
	}
	if got := out.Previous["requests"].(float64); got != 0 {
		t.Errorf("全部区间不应有上一周期，得到 %v 次", got)
	}

	// 跨度超过一天按自然日聚合，首尾分别落在最早一天和今天。
	rec = httptest.NewRecorder()
	s.statsSeries(rec, httptest.NewRequest(http.MethodGet, "/api/stats/series?range=all", nil))
	var series struct {
		StepMs int64 `json:"step_ms"`
		Points []struct {
			Time     int64 `json:"time"`
			Requests int64 `json:"requests"`
		} `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &series); err != nil {
		t.Fatal(err)
	}
	if series.StepMs != 86400000 {
		t.Errorf("全部区间跨天时应按天聚合，得到 step_ms=%d", series.StepMs)
	}
	if len(series.Points) != 41 {
		t.Fatalf("应有 41 个天点，得到 %d", len(series.Points))
	}
	if series.Points[0].Time != oldDay.UnixMilli() || series.Points[0].Requests != 1 {
		t.Errorf("首个天点应为最早记录所在日且含 1 次请求，得到 %+v", series.Points[0])
	}
	if last := series.Points[len(series.Points)-1]; last.Time != todayStart.UnixMilli() || last.Requests != 1 {
		t.Errorf("最后一个天点应为今天且含 1 次请求，得到 %+v", last)
	}
}

// 没有历史数据时，「全部」退化为今天，不会因为取不到起点而报错。
func TestStatsRangeAllWithoutData(t *testing.T) {
	s, _ := newTestServer(t, "stats-range-all-empty")
	now := time.Now().In(dashboardLocation)
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())

	rng := s.statRangeFor("all", now)
	if rng.Start.UnixMilli() != todayStart.UnixMilli() {
		t.Errorf("没有数据时应从今天开始，得到 %s", rng.Start)
	}
	if rng.Step != time.Hour {
		t.Errorf("一天以内应按小时聚合，得到 %s", rng.Step)
	}
}

// ---------- 静态资源缓存 ----------
func TestContentHashStableAndDistinct(t *testing.T) {
	a := []byte("console.log('a')")
	b := []byte("console.log('b')")
	if contentHash(a) != contentHash([]byte("console.log('a')")) {
		t.Error("相同内容应得到相同哈希")
	}
	if contentHash(a) == contentHash(b) {
		t.Error("不同内容不应得到相同哈希")
	}
	if contentHash(a) == "" {
		t.Error("哈希不应为空")
	}
}

func TestEtagMatches(t *testing.T) {
	tag := `"abc123"`
	cases := []struct {
		header string
		want   bool
	}{
		{"", false},
		{`"abc123"`, true},
		{`"other"`, false},
		{`"other", "abc123"`, true},
		{`W/"abc123"`, true},
		{"*", true},
		{` "abc123" `, true},
	}
	for _, c := range cases {
		if got := etagMatches(c.header, tag); got != c.want {
			t.Errorf("etagMatches(%q) = %v，期望 %v", c.header, got, c.want)
		}
	}
}

// 静态资源必须带 ETag 且要求浏览器每次验证：
// 否则升级二进制后，浏览器会继续用缓存里的旧前端。
func TestStaticAssetsAreRevalidated(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/s.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := New(st)

	req := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	rec := httptest.NewRecorder()
	s.serveStatic(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d", rec.Code)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("静态资源必须带 ETag")
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control 应为 no-cache（每次验证），得到 %q", cc)
	}

	// 带上相同 ETag 再请求，应返回 304 且没有响应体
	req2 := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	req2.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	s.serveStatic(rec2, req2)
	if rec2.Code != http.StatusNotModified {
		t.Errorf("ETag 命中时应返回 304，得到 %d", rec2.Code)
	}
	if rec2.Body.Len() != 0 {
		t.Errorf("304 不应有响应体，得到 %d 字节", rec2.Body.Len())
	}
}

func TestStaticAssetsGzip(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/s.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := New(st)

	req := httptest.NewRequest(http.MethodGet, "/assets/pages-more.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	s.serveStatic(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d", rec.Code)
	}
	if enc := rec.Header().Get("Content-Encoding"); enc != "gzip" {
		t.Fatalf("Accept-Encoding 为 gzip 时应返回 gzip，得到 %q", enc)
	}
	if vary := rec.Header().Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
		t.Errorf("Vary 应包含 Accept-Encoding，得到 %q", vary)
	}
	zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("解压失败: %v", err)
	}
	defer zr.Close()
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("读取解压内容失败: %v", err)
	}
	want, err := s.readAsset("assets/pages-more.js")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("gzip 解压后的内容与原资源不一致")
	}
	if rec.Body.Len() >= len(want) {
		t.Errorf("压缩后 %d 字节，不应大于原文 %d 字节", rec.Body.Len(), len(want))
	}
}

// 重试明细必须原样落进日志，前端才能点开重试徽章看历史。
func TestRecordPersistsAttempts(t *testing.T) {
	s, st := newTestServer(t, "attempts")

	req := &relay.Request{Path: "/v1/chat/completions", Method: http.MethodPost}
	res := &relay.Result{
		ModelID: "hist/model", ChannelID: "B", UpstreamModel: "m",
		StatusCode: http.StatusOK, Retries: 1, Affinity: true,
		KeyIndex: 2, KeyMasked: "sk-b****2222", KeyNote: "备用账号", KeyAffinity: true,
		Attempts: []store.LogAttempt{
			{ChannelID: "A", ChannelName: "主线路", UpstreamModel: "m",
				KeyIndex: 1, KeyMasked: "sk-a****1111", KeyNote: "主账号", KeyAffinity: true,
				StatusCode: http.StatusInternalServerError, LatencyMs: 12, Error: "渠道「A」返回 500: boom"},
			{ChannelID: "B", ChannelName: "备用线路", UpstreamModel: "m",
				KeyIndex: 2, KeyMasked: "sk-b****2222", KeyNote: "备用账号",
				StatusCode: http.StatusOK, LatencyMs: 8},
		},
	}
	s.record(store.Token{ID: "tk", Name: "测试密钥"}, req, res)

	logs, total, err := st.QueryLogs(store.LogFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(logs) != 1 {
		t.Fatalf("应写入 1 条日志，得到 total=%d len=%d", total, len(logs))
	}
	got := logs[0]
	if got.Retries != 1 || len(got.Attempts) != 2 {
		t.Fatalf("重试信息未持久化: %+v", got)
	}
	if got.Attempts[0].ChannelName != "主线路" || got.Attempts[0].StatusCode != 500 ||
		!strings.Contains(got.Attempts[0].Error, "boom") ||
		got.Attempts[0].KeyNote != "主账号" || got.Attempts[0].KeyMasked != "sk-a****1111" {
		t.Errorf("第一次尝试明细错误: %+v", got.Attempts[0])
	}
	if got.Attempts[1].ChannelID != "B" || got.Attempts[1].StatusCode != 200 ||
		got.Attempts[1].Error != "" || got.Attempts[1].KeyNote != "备用账号" {
		t.Errorf("第二次尝试明细错误: %+v", got.Attempts[1])
	}
	if got.KeyNote != "备用账号" || got.KeyMasked != "sk-b****2222" {
		t.Errorf("最终 Key 备注未持久化: %+v", got)
	}
	if !got.Affinity {
		t.Error("亲和标记未持久化")
	}
	if !got.KeyAffinity {
		t.Error("Key 亲和标记未持久化")
	}
	if !got.Attempts[0].KeyAffinity {
		t.Error("尝试明细里的 Key 亲和标记未持久化")
	}
}

// 估算出来的用量要落进日志，前端才能在 token 旁标注「估算」。
func TestRecordPersistsUsageEstimate(t *testing.T) {
	s, st := newTestServer(t, "usage-estimate")
	res := &relay.Result{
		ModelID: "x", ChannelID: "A", StatusCode: http.StatusOK,
		Usage:          upstream.Usage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12},
		UsageEstimate:  true,
		OutputEstimate: true,
	}
	s.record(store.Token{ID: "tk", Name: "测试密钥"}, &relay.Request{Path: "/v1/chat/completions"}, res)

	logs, _, err := st.QueryLogs(store.LogFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("应写入 1 条日志，得到 %d", len(logs))
	}
	if !logs[0].UsageEstimate {
		t.Error("估算标记未持久化")
	}
	if !logs[0].OutputEstimate {
		t.Error("输出估算标记未持久化")
	}
}

// 日志要把「调用方实际看到的错误」和「内部原因」分开存：
// 渠道全在冷却时对外只有笼统提示，排查时还得能看到冷却这个真实原因。
func TestRecordLogsClientErrorAndInternalReason(t *testing.T) {
	s, st := newTestServer(t, "log-error")
	res := &relay.Result{
		ModelID:     "x",
		ChannelID:   "A",
		ChannelName: "主线路",
		StatusCode:  http.StatusServiceUnavailable,
		ClientErr:   "模型「x」当前没有可用渠道",
		Err:         "所有路由都在失败冷却中",
	}
	s.record(store.Token{ID: "tk", Name: "测试密钥"}, &relay.Request{Path: "/v1/chat/completions"}, res)

	logs, _, err := st.QueryLogs(store.LogFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("应写入 1 条日志，得到 %d", len(logs))
	}
	got := logs[0]
	if got.ClientError != "模型「x」当前没有可用渠道" {
		t.Errorf("对外返回内容不正确：%q", got.ClientError)
	}
	if got.Error != "所有路由都在失败冷却中" {
		t.Errorf("内部原因不正确：%q", got.Error)
	}
	if got.ChannelName != "主线路" {
		t.Errorf("渠道名称不正确：%q", got.ChannelName)
	}
}

// 错误覆写「覆写为正文」：调用方收到的是 200 正常回复，日志要按成功归类
// （前端显示黄色 200），内部原因仍保留，且不计入失败统计。
func TestRecordErrorAsContentCountsAsSuccess(t *testing.T) {
	s, st := newTestServer(t, "log-as-content")
	res := &relay.Result{
		ModelID:    "x",
		ChannelID:  "A",
		StatusCode: http.StatusOK,
		ClientErr:  "上游异常，请稍后再试",
		Err:        "upstream status 500",
		AsContent:  true,
	}
	s.record(store.Token{ID: "tk", Name: "测试密钥"}, &relay.Request{Path: "/v1/chat/completions"}, res)

	logs, _, err := st.QueryLogs(store.LogFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("应写入 1 条日志，得到 %d", len(logs))
	}
	got := logs[0]
	if !got.AsContent || got.StatusCode != http.StatusOK {
		t.Fatalf("覆写为正文应按 200 并带上标记落库: %+v", got)
	}
	if got.Error != "upstream status 500" {
		t.Errorf("内部失败原因应保留用于排查：%q", got.Error)
	}

	success, total, err := st.QueryLogs(store.LogFilter{Status: "success", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(success) != 1 {
		t.Errorf("覆写为正文的记录应出现在「成功」筛选里，得到 total=%d", total)
	}
	if _, total, err := st.QueryLogs(store.LogFilter{Status: "error", Limit: 10}); err != nil {
		t.Fatal(err)
	} else if total != 0 {
		t.Errorf("覆写为正文不应算作失败，失败筛选里却有 %d 条", total)
	}

	now := time.Now()
	buckets, err := st.RangeStats(now.Add(-time.Hour).UnixMilli(), now.Add(time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	var requests, errs int64
	for _, b := range buckets {
		requests += b.Requests
		errs += b.Errors
	}
	if requests != 1 || errs != 0 {
		t.Errorf("统计应为 1 次请求 / 0 次失败，得到 %d / %d", requests, errs)
	}
}

// 模型已禁用对外等同于不存在（404），仍是配置侧拒绝：不写错误日志、不进统计、不消耗额度。
func TestDisabledModelSkipsLogAndStats(t *testing.T) {
	s, st := newTestServer(t, "disabled-skip")
	key, err := s.EnsureDefaultToken()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if err := st.SaveModel(store.Model{
		ID: "off", Type: store.ModelTypeCustom, Enabled: false, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	gw := httptest.NewServer(s.Handler())
	defer gw.Close()

	req, err := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"off","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "模型「off」不存在") {
		t.Fatalf("禁用模型对外应按不存在返回 404，得到 %d（%s）", resp.StatusCode, body)
	}

	if _, total, err := st.QueryLogs(store.LogFilter{Limit: 10}); err != nil {
		t.Fatal(err)
	} else if total != 0 {
		t.Errorf("模型禁用不应写日志，得到 %d 条", total)
	}
	buckets, err := st.RangeStats(0, time.Now().UnixMilli()+60000)
	if err != nil {
		t.Fatal(err)
	}
	if len(buckets) != 0 {
		t.Errorf("模型禁用不应进统计，得到 %d 个小时桶", len(buckets))
	}
	tok, err := st.FindTokenByKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if tok.UsedQuota != 0 {
		t.Errorf("模型禁用不应消耗额度，得到 %d", tok.UsedQuota)
	}
}

// 端到端复现线上现象：客户端读到 [DONE] 后立刻关闭连接，而上游还保持连接。
// 这条请求已经完整收完，日志不能记成「客户端已断开」。
func TestClientDisconnectAfterDoneIsNotLoggedCanceled(t *testing.T) {
	s, st := newTestServer(t, "disconnect-done")
	now := time.Now().UnixMilli()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		// 上游不主动收尾，模拟「客户端先挂断、网关还在等上游 EOF」的竞态。
		<-r.Context().Done()
	}))
	defer up.Close()

	if err := st.SaveChannel(store.Channel{
		ID: "e2e-ch", Name: "端到端线路", Type: store.ChannelOpenAI, BaseURL: up.URL,
		Models: []string{"m"}, Enabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(store.Model{
		ID: "e2e/model", Type: store.ModelTypeCustom,
		Routes:  []store.Route{{ChannelID: "e2e-ch", Upstream: "m"}},
		Enabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	key, err := s.EnsureDefaultToken()
	if err != nil {
		t.Fatal(err)
	}

	gw := httptest.NewServer(s.Handler())
	defer gw.Close()

	req, err := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"e2e/model","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(resp.Body)
	for {
		line, rerr := br.ReadString('\n')
		if rerr != nil {
			resp.Body.Close()
			t.Fatalf("读取流失败: %v", rerr)
		}
		if strings.Contains(line, "[DONE]") {
			break
		}
	}
	// 收到 [DONE] 立即断开，与线上客户端行为一致。
	resp.Body.Close()

	var logs []store.Log
	for i := 0; i < 100; i++ {
		logs, _, err = st.QueryLogs(store.LogFilter{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(logs) != 1 {
		t.Fatalf("应写入 1 条日志，得到 %d 条", len(logs))
	}
	got := logs[0]
	if got.Canceled {
		t.Fatalf("收到 [DONE] 后断开不应记为取消: %+v", got)
	}
	if got.Error != "" || got.StatusCode != http.StatusOK {
		t.Fatalf("应记为成功的 200，得到 status=%d err=%q", got.StatusCode, got.Error)
	}
	if got.CompletionTokens != 2 || got.TotalTokens != 5 {
		t.Fatalf("应保留上游上报的用量，得到 %+v", got)
	}
}

// API 密钥只能调用模型端点：文件、微调等账号级接口必须在网关层拒绝，
// 不能带着管理员的渠道密钥打到上游。
func TestAPIKeyOnlyReachesModelEndpoints(t *testing.T) {
	s, st := newTestServer(t, "api-scope")
	key, err := s.EnsureDefaultToken()
	if err != nil {
		t.Fatal(err)
	}

	var upstreamHits int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&upstreamHits, 1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer up.Close()

	now := time.Now().UnixMilli()
	if err := st.SaveChannel(store.Channel{
		ID: "A", Type: store.ChannelOpenAI, BaseURL: up.URL,
		Models: []string{"a"}, Enabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(store.Model{
		ID: "A/a", Type: store.ModelTypeChannel, ChannelID: "A", Upstream: "a",
		Enabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	gw := httptest.NewServer(s.Handler())
	defer gw.Close()

	do := func(method, path, body string) int {
		t.Helper()
		req, err := http.NewRequest(method, gw.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	denied := []struct{ method, path string }{
		{http.MethodDelete, "/v1/files/file-abc"},
		{http.MethodGet, "/v1/files"},
		{http.MethodPost, "/v1/fine_tuning/jobs"},
		{http.MethodPost, "/v1/batches"},
		{http.MethodPut, "/v1/chat/completions"},
		{http.MethodGet, "/v1/chat/completions"},
	}
	for _, c := range denied {
		body := `{"model":"A/a"}`
		if code := do(c.method, c.path, body); code != http.StatusNotFound {
			t.Errorf("%s %s 应返回 404，得到 %d", c.method, c.path, code)
		}
	}
	if got := atomic.LoadInt32(&upstreamHits); got != 0 {
		t.Fatalf("被拒绝的请求不应打到上游，实际上游收到 %d 次", got)
	}

	body := `{"model":"A/a","messages":[{"role":"user","content":"hi"}]}`
	if code := do(http.MethodPost, "/v1/chat/completions", body); code != http.StatusOK {
		t.Fatalf("正常模型调用应成功，得到 %d", code)
	}
	if got := atomic.LoadInt32(&upstreamHits); got != 1 {
		t.Fatalf("正常调用应转发 1 次，实际上游收到 %d 次", got)
	}
}

// 管理接口不能把任意 Origin 反射回来，也不能允许携带 Cookie 的跨站读取。
func TestAdminAPIDoesNotReflectCORS(t *testing.T) {
	s, _ := newTestServer(t, "cors-admin")
	gw := httptest.NewServer(s.Handler())
	defer gw.Close()

	req, err := http.NewRequest(http.MethodGet, gw.URL+"/api/settings", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "http://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("管理接口不应回显 CORS 来源，得到 %q", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("管理接口不应允许携带凭证，得到 %q", got)
	}
}

// 对外 /v1 仍允许浏览器 SDK 跨域调用，但不需要 Cookie 凭证。
func TestV1APICORSAllowsOriginWithoutCredentials(t *testing.T) {
	s, _ := newTestServer(t, "cors-v1")
	key, err := s.EnsureDefaultToken()
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(s.Handler())
	defer gw.Close()

	req, err := http.NewRequest(http.MethodGet, gw.URL+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "http://example.com" {
		t.Errorf("对外接口应回显来源，得到 %q", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("对外接口不需要携带凭证，得到 %q", got)
	}
}

// 配置 allow_origins 白名单后，/v1 只对列表内的来源回显 CORS 头；
// 留空或 * 恢复默认的反射行为。
func TestV1APICORSAllowOriginsList(t *testing.T) {
	s, st := newTestServer(t, "cors-allowlist")
	key, err := s.EnsureDefaultToken()
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(s.Handler())
	defer gw.Close()

	probe := func(origin string) string {
		req, err := http.NewRequest(http.MethodGet, gw.URL+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", origin)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.Header.Get("Access-Control-Allow-Origin")
	}

	// 未配置白名单：任意来源都反射
	if got := probe("http://evil.example"); got != "http://evil.example" {
		t.Fatalf("未配置白名单时应反射来源，得到 %q", got)
	}

	cur, err := st.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	cur.AllowOrigins = "https://a.example, https://b.example"
	if err := st.SaveSettings(cur); err != nil {
		t.Fatal(err)
	}

	if got := probe("https://a.example"); got != "https://a.example" {
		t.Errorf("白名单内的来源应放行，得到 %q", got)
	}
	if got := probe("http://evil.example"); got != "" {
		t.Errorf("白名单外的来源不应回显 CORS，得到 %q", got)
	}
	if got := probe("https://a.EXAMPLE"); got == "" {
		t.Errorf("来源比较应忽略大小写")
	}

	cur.AllowOrigins = "*"
	if err := st.SaveSettings(cur); err != nil {
		t.Fatal(err)
	}
	if got := probe("http://any.example"); got != "http://any.example" {
		t.Errorf("* 应放行全部来源，得到 %q", got)
	}
}

// POST /api/models 只用于新建：ID 已被占用（无论被渠道模型还是自定义模型占用）
// 必须返回 409，不能把请求当成编辑静默覆盖已有模型。PUT 编辑自身不受影响。
func TestSaveModelRejectsCreateOnExistingID(t *testing.T) {
	s, _ := newTestServer(t, "model-create-conflict")
	save := func(method, pathValue, body string) int {
		t.Helper()
		req := httptest.NewRequest(method, "/api/models", strings.NewReader(body))
		if pathValue != "" {
			req.SetPathValue("id", pathValue)
		}
		rec := httptest.NewRecorder()
		s.saveModel(rec, req)
		return rec.Code
	}

	if code := save(http.MethodPost, "", `{"id":"A/glm","type":"custom","routes":[]}`); code != http.StatusOK {
		t.Fatalf("新建自定义模型应成功，得到 %d", code)
	}
	if code := save(http.MethodPost, "", `{"id":"A/glm","type":"custom","routes":[]}`); code != http.StatusConflict {
		t.Errorf("POST 占用已存在的 ID 应返回 409，得到 %d", code)
	}
	if code := save(http.MethodPost, "", `{"id":"A/glm","type":"channel","channel_id":"A","upstream":"glm"}`); code != http.StatusConflict {
		t.Errorf("POST 渠道模型占用已存在的 ID 应返回 409，得到 %d", code)
	}
	if code := save(http.MethodPut, "A/glm", `{"id":"A/glm","type":"custom","routes":[],"display_name":"改名测试"}`); code != http.StatusOK {
		t.Errorf("PUT 编辑已有模型应成功，得到 %d", code)
	}
	m, err := s.store.GetModel("A/glm")
	if err != nil || m.Type != store.ModelTypeCustom || m.DisplayName != "改名测试" {
		t.Errorf("PUT 编辑后模型应保持自定义类型并更新字段，得到 %+v err=%v", m, err)
	}
}

// 已有渠道模型的归属（channel_id / upstream）不允许修改：
// 派生 ID 变化会绕过改名检查，旧记录不删、按新 ID 覆盖已有模型。
func TestSaveModelRejectsChannelBelongingChange(t *testing.T) {
	s, _ := newTestServer(t, "model-channel-belonging")
	save := func(pathValue, body string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/models", strings.NewReader(body))
		req.SetPathValue("id", pathValue)
		rec := httptest.NewRecorder()
		s.saveModel(rec, req)
		return rec.Code
	}

	if code := save("ch1/glm", `{"id":"ch1/glm","type":"channel","channel_id":"ch1","upstream":"glm"}`); code != http.StatusOK {
		t.Fatalf("新建渠道模型应成功，得到 %d", code)
	}
	if code := save("ch1/glm", `{"id":"ch1/glm","type":"channel","channel_id":"ch2","upstream":"glm"}`); code != http.StatusBadRequest {
		t.Errorf("修改渠道归属应返回 400，得到 %d", code)
	}
	if code := save("ch1/glm", `{"id":"ch1/glm","type":"channel","channel_id":"ch1","upstream":"glm4"}`); code != http.StatusBadRequest {
		t.Errorf("修改上游模型名应返回 400，得到 %d", code)
	}
	if code := save("ch1/glm", `{"id":"ch1/glm","type":"channel","channel_id":"ch1","upstream":"glm","timeout":120}`); code != http.StatusOK {
		t.Errorf("原归属保存应成功，得到 %d", code)
	}
	if _, err := s.store.GetModel("ch2/glm"); err == nil {
		t.Errorf("不应产生 ch2/glm 脏记录")
	}
	if m, err := s.store.GetModel("ch1/glm"); err != nil || m.Timeout != 120 {
		t.Errorf("原记录应保留且字段已更新，得到 %+v err=%v", m, err)
	}
}

// 同站（同主机不同端口）的页面也能带上 SameSite=Lax 的 Cookie，
// 因此管理端写操作必须校验 Origin / Sec-Fetch-Site。
func TestAdminMutationRejectsCrossSite(t *testing.T) {
	s, _ := newTestServer(t, "csrf-admin")
	gw := httptest.NewServer(s.Handler())
	defer gw.Close()
	sess, err := s.issueSession()
	if err != nil {
		t.Fatal(err)
	}

	do := func(method, path, origin, secFetch string) int {
		t.Helper()
		req, err := http.NewRequest(method, gw.URL+path, strings.NewReader(`{"site_name":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess})
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if secFetch != "" {
			req.Header.Set("Sec-Fetch-Site", secFetch)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	if code := do(http.MethodPut, "/api/settings", "http://127.0.0.1:9999", ""); code != http.StatusForbidden {
		t.Errorf("跨源写请求应返回 403，得到 %d", code)
	}
	if code := do(http.MethodPut, "/api/settings", "", "same-site"); code != http.StatusForbidden {
		t.Errorf("同站写请求应返回 403，得到 %d", code)
	}
	if code := do(http.MethodPut, "/api/settings", gw.URL, "same-origin"); code != http.StatusOK {
		t.Errorf("同源写请求应成功，得到 %d", code)
	}
	if code := do(http.MethodPut, "/api/settings", "", ""); code != http.StatusOK {
		t.Errorf("不带浏览器来源头的脚本请求应成功，得到 %d", code)
	}

	// 反向代理改写 Host 时，代理写入的 X-Forwarded-Host 应被接受。
	req, err := http.NewRequest(http.MethodPut, gw.URL+"/api/settings", strings.NewReader(`{"site_name":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://gateway.example")
	req.Header.Set("X-Forwarded-Host", "gateway.example")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("代理改写 Host 的同源写请求应成功，得到 %d", resp.StatusCode)
	}
}

// PUT 只更新请求里出现的字段，切换启用状态不能清空额度、过期时间、
// 模型权限和备注。
func TestTokenPartialUpdateKeepsFields(t *testing.T) {
	s, _ := newTestServer(t, "token-partial")
	gw := httptest.NewServer(s.Handler())
	defer gw.Close()
	sess, err := s.issueSession()
	if err != nil {
		t.Fatal(err)
	}

	request := func(method, path, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, gw.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := request(http.MethodPost, "/api/tokens",
		`{"name":"测试","enabled":true,"expires_at":4102444800000,"quota_limit":123456,"allowed_models":["gpt-4o"],"allowed_ips":[" 192.168.1.10 ","10.0.0.0/8","192.168.1.10"],"remark":"重要"}`)
	var created store.Token
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	resp = request(http.MethodPut, "/api/tokens/"+created.ID,
		`{"id":"`+created.ID+`","name":"测试","enabled":false}`)
	resp.Body.Close()

	got, err := s.store.GetToken(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Enabled {
		t.Error("启用状态应已切换为禁用")
	}
	if got.ExpiresAt != 4102444800000 {
		t.Errorf("过期时间不应被清空，得到 %d", got.ExpiresAt)
	}
	if got.QuotaLimit != 123456 {
		t.Errorf("额度上限不应被清空，得到 %d", got.QuotaLimit)
	}
	if len(got.AllowedModels) != 1 || got.AllowedModels[0] != "gpt-4o" {
		t.Errorf("模型权限不应被清空，得到 %v", got.AllowedModels)
	}
	if len(got.AllowedIPs) != 2 || got.AllowedIPs[0] != "192.168.1.10" || got.AllowedIPs[1] != "10.0.0.0/8" {
		t.Errorf("IP 限制应去重去空白并保留，得到 %v", got.AllowedIPs)
	}
	if got.Remark != "重要" {
		t.Errorf("备注不应被清空，得到 %q", got.Remark)
	}

	resp = request(http.MethodPut, "/api/tokens/"+created.ID,
		`{"id":"`+created.ID+`","allowed_ips":["999.1.1.1"]}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("非法 IP 规则应返回 400，得到 %d", resp.StatusCode)
	}
	resp.Body.Close()
	got, err = s.store.GetToken(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.AllowedIPs) != 2 {
		t.Errorf("非法规则不应覆盖已保存的 IP 限制，得到 %v", got.AllowedIPs)
	}
}

func TestTokenKeyEditing(t *testing.T) {
	s, st := newTestServer(t, "token-key-edit")
	gw := httptest.NewServer(s.Handler())
	defer gw.Close()
	sess, err := s.issueSession()
	if err != nil {
		t.Fatal(err)
	}

	request := func(method, path, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, gw.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, data
	}
	create := func(body string) (store.Token, int, []byte) {
		t.Helper()
		status, data := request(http.MethodPost, "/api/tokens", body)
		var token store.Token
		if status == http.StatusOK {
			if err := json.Unmarshal(data, &token); err != nil {
				t.Fatal(err)
			}
		}
		return token, status, data
	}

	created, status, body := create(`{"name":"第一个","key":"  sk-one-custom  ","enabled":true,"expires_at":4102444800000,"quota_limit":1000,"allowed_models":["gpt-4o"],"allowed_ips":["127.0.0.1"],"remark":"保留我"}`)
	if status != http.StatusOK {
		t.Fatalf("创建自定义密钥应成功，得到 %d：%s", status, body)
	}
	if created.Key != "sk-one-custom" {
		t.Fatalf("创建时应清理密钥首尾空白，得到 %q", created.Key)
	}
	created.UsedQuota = 42
	created.LastUsedAt = 123456
	if err := st.SaveToken(created); err != nil {
		t.Fatal(err)
	}

	second, status, body := create(`{"name":"第二个","key":"sk-two-custom"}`)
	if status != http.StatusOK {
		t.Fatalf("创建第二个令牌应成功，得到 %d：%s", status, body)
	}
	generated, status, body := create(`{"name":"自动密钥","key":"  "}`)
	if status != http.StatusOK {
		t.Fatalf("新增令牌留空密钥应自动生成，得到 %d：%s", status, body)
	}
	if !strings.HasPrefix(generated.Key, "sk-ldm-") || generated.Key == second.Key {
		t.Errorf("留空创建应生成独立随机密钥，得到 %q", generated.Key)
	}
	if _, status, body = create(`{"name":"重复密钥","key":"sk-two-custom"}`); status != http.StatusConflict {
		t.Errorf("新增重复密钥应返回 409，得到 %d：%s", status, body)
	}

	status, body = request(http.MethodPut, "/api/tokens/"+created.ID, `{"key":"  sk-one-renamed  "}`)
	if status != http.StatusOK {
		t.Fatalf("编辑密钥应成功，得到 %d：%s", status, body)
	}
	got, err := st.GetToken(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Key != "sk-one-renamed" {
		t.Errorf("编辑后密钥应清理首尾空白并保存，得到 %q", got.Key)
	}
	if got.CreatedAt != created.CreatedAt || got.UsedQuota != 42 || got.LastUsedAt != 123456 || got.QuotaLimit != 1000 || got.ExpiresAt != 4102444800000 {
		t.Errorf("修改密钥不应改变令牌时间、额度和用量：%+v", got)
	}
	if len(got.AllowedModels) != 1 || got.AllowedModels[0] != "gpt-4o" || len(got.AllowedIPs) != 1 || got.AllowedIPs[0] != "127.0.0.1" || got.Remark != "保留我" {
		t.Errorf("修改密钥不应改变权限和备注：%+v", got)
	}

	callKey := func(key string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, gw.URL+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := callKey("sk-one-custom"); code != http.StatusUnauthorized {
		t.Errorf("旧密钥修改后应立即失效，得到 %d", code)
	}
	if code := callKey("sk-one-renamed"); code != http.StatusOK {
		t.Errorf("新密钥保存后应立即生效，得到 %d", code)
	}

	if status, body = request(http.MethodPut, "/api/tokens/"+created.ID, `{"key":"sk-one-renamed"}`); status != http.StatusOK {
		t.Errorf("保存自身原密钥应成功，得到 %d：%s", status, body)
	}
	if status, body = request(http.MethodPut, "/api/tokens/"+created.ID, `{"key":"   "}`); status != http.StatusBadRequest {
		t.Errorf("编辑时空密钥应返回 400，得到 %d：%s", status, body)
	}
	if status, body = request(http.MethodPut, "/api/tokens/"+created.ID, `{"key":"sk-two-custom"}`); status != http.StatusConflict {
		t.Errorf("编辑为其他令牌的密钥应返回 409，得到 %d：%s", status, body)
	}
	if status, body = request(http.MethodPut, "/api/tokens/"+created.ID, `{"enabled":false}`); status != http.StatusOK {
		t.Errorf("不带 key 的部分更新应成功，得到 %d：%s", status, body)
	}
	got, err = st.GetToken(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Key != "sk-one-renamed" {
		t.Errorf("失败或不带 key 的更新不应覆盖当前密钥，得到 %q", got.Key)
	}
	if got.Enabled {
		t.Error("不带 key 的部分更新仍应更新启用状态")
	}
}

// 开发模式从磁盘读资源时，必须把路径限制在 DevDir 内。
func TestDevAssetRejectsTraversal(t *testing.T) {
	s, _ := newTestServer(t, "dev-asset")
	base := t.TempDir()
	root := filepath.Join(base, "web")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	s.DevDir = root
	if err := os.WriteFile(filepath.Join(root, "ok.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(base, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	if data, err := s.readAsset("ok.txt"); err != nil || string(data) != "ok" {
		t.Fatalf("正常资源应可读取，得到 %q / %v", data, err)
	}
	if _, err := s.readAsset("../secret.txt"); err == nil {
		t.Error("斜杠路径穿越应被拒绝")
	}
	if _, err := s.readAsset(`..\secret.txt`); err == nil {
		t.Error("反斜杠路径穿越应被拒绝")
	}

	req := httptest.NewRequest(http.MethodGet, "/..%5Csecret.txt", nil)
	rec := httptest.NewRecorder()
	s.serveStatic(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("带反斜杠的静态请求应返回 404，得到 %d", rec.Code)
	}
}

// 看板按模型拆分：总览返回每个模型的序列，单模型视图只返回该模型的分项。
func TestStatsModelScope(t *testing.T) {
	s, _ := newTestServer(t, "stats-model-scope")
	now := time.Now().In(dashboardLocation)
	_ = s.store.RecordStat(store.Log{Time: now.UnixMilli(), ModelID: "a", StatusCode: 200, TotalTokens: 10, PromptTokens: 4, CompletionTokens: 6})
	_ = s.store.RecordStat(store.Log{Time: now.UnixMilli(), ModelID: "a", StatusCode: 500, Error: "boom"})
	_ = s.store.RecordStat(store.Log{Time: now.UnixMilli(), ModelID: "b", StatusCode: 200, TotalTokens: 3})

	// 总览：两个模型各自的序列都要在
	rec := httptest.NewRecorder()
	s.statsSeries(rec, httptest.NewRequest(http.MethodGet, "/api/stats/series?range=today", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	var all struct {
		Points []struct {
			Requests int64 `json:"requests"`
			Errors   int64 `json:"errors"`
		} `json:"points"`
		ModelSeries map[string]struct {
			Requests []int64 `json:"requests"`
			Errors   []int64 `json:"errors"`
		} `json:"model_series"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if len(all.ModelSeries) != 2 {
		t.Fatalf("应有 2 个模型的序列，得到 %d", len(all.ModelSeries))
	}
	if got := all.ModelSeries["a"].Requests[len(all.ModelSeries["a"].Requests)-1]; got != 2 {
		t.Errorf("模型 a 应有 2 次请求，得到 %d", got)
	}
	if got := all.ModelSeries["a"].Errors[len(all.ModelSeries["a"].Errors)-1]; got != 1 {
		t.Errorf("模型 a 应有 1 次失败，得到 %d", got)
	}
	last := all.Points[len(all.Points)-1]
	if last.Requests != 3 || last.Errors != 1 {
		t.Errorf("全部应有 3 次请求 1 次失败，得到 %d / %d", last.Requests, last.Errors)
	}

	// 单模型视图：只统计该模型
	rec = httptest.NewRecorder()
	s.statsSeries(rec, httptest.NewRequest(http.MethodGet, "/api/stats/series?range=today&model=a", nil))
	var one struct {
		Points []struct {
			Requests     int64 `json:"requests"`
			Errors       int64 `json:"errors"`
			TotalTokens  int64 `json:"total_tokens"`
			PromptTokens int64 `json:"prompt_tokens"`
		} `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &one); err != nil {
		t.Fatal(err)
	}
	p := one.Points[len(one.Points)-1]
	if p.Requests != 2 || p.Errors != 1 {
		t.Errorf("模型 a 应有 2 次请求 1 次失败，得到 %d / %d", p.Requests, p.Errors)
	}
	if p.TotalTokens != 10 || p.PromptTokens != 4 {
		t.Errorf("模型 a 应有 10 Token（输入 4），得到 %d / %d", p.TotalTokens, p.PromptTokens)
	}

	// 单模型总览：请求数、失败数、成功率都按该模型算
	rec = httptest.NewRecorder()
	s.statsOverview(rec, httptest.NewRequest(http.MethodGet, "/api/stats/overview?range=today&model=a", nil))
	var ov struct {
		Model   string         `json:"model"`
		Current map[string]any `json:"current"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.Model != "a" {
		t.Errorf("应回显模型 a，得到 %s", ov.Model)
	}
	if got := ov.Current["requests"].(float64); got != 2 {
		t.Errorf("模型 a 应有 2 次请求，得到 %v", got)
	}
	if got := ov.Current["errors"].(float64); got != 1 {
		t.Errorf("模型 a 应有 1 次失败，得到 %v", got)
	}
	if got := ov.Current["success_rate"].(float64); got != 50 {
		t.Errorf("模型 a 成功率应为 50，得到 %v", got)
	}

	// 分布接口里每个模型要带上失败数
	rec = httptest.NewRecorder()
	s.statsBreakdown(rec, httptest.NewRequest(http.MethodGet, "/api/stats/breakdown?range=today", nil))
	var bd struct {
		Models []struct {
			Name   string `json:"name"`
			Value  int64  `json:"value"`
			Errors int64  `json:"errors"`
		} `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bd); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range bd.Models {
		if m.Name == "a" {
			found = true
			if m.Value != 2 || m.Errors != 1 {
				t.Errorf("模型 a 应为 2 次请求 1 次失败，得到 %d / %d", m.Value, m.Errors)
			}
		}
	}
	if !found {
		t.Error("分布里应包含模型 a")
	}
}

// 老版本只记了 ModelCounts / ModelErrors，升级后仍要能按模型出数。
func TestStatsLegacyModelCountsMerged(t *testing.T) {
	b := store.Bucket{
		ModelCounts: map[string]int64{"a": 3},
		ModelErrors: map[string]int64{"a": 1},
	}
	ms := b.ModelStatOf("a")
	if ms.Requests != 3 || ms.Errors != 1 {
		t.Errorf("老数据应合并出 3 次请求 1 次失败，得到 %d / %d", ms.Requests, ms.Errors)
	}
	merged := b.ModelStatsMerged()
	if len(merged) != 1 || merged["a"].Requests != 3 {
		t.Errorf("老数据应合并出模型 a 的统计，得到 %v", merged)
	}
}
