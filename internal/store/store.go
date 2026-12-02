package store

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("already exists")
)

var (
	bChannels  = []byte("channels")
	bModels    = []byte("models")
	bProviders = []byte("providers")
	bTokens    = []byte("tokens")
	bLogs      = []byte("logs")
	bStats     = []byte("stats")
	bSettings  = []byte("settings")
	bMeta      = []byte("meta")
)

// Store 是全部持久化状态的入口。bbolt 只允许单个写事务，这里用一把互斥锁串行化写入。
type Store struct {
	db *bolt.DB
	mu sync.Mutex
}

func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bChannels, bModels, bProviders, bTokens, bLogs, bStats, bSettings, bMeta} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	if err := s.backfillStatsDetails(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Path 返回数据库文件路径，供需要同目录存放文件的调用方使用。
func (s *Store) Path() string { return s.db.Path() }

// WithWriteLock 在 fn 执行期间持有写锁，阻塞所有写操作（保存、删除、日志、统计等）。
// 备份导出用它保证各个范围读到的数据来自同一时刻，不会与写入交错。
// fn 内部只能调用读方法，否则会重复加锁造成死锁。
func (s *Store) WithWriteLock(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn()
}

func put(b *bolt.Bucket, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.Put([]byte(key), data)
}

func get[T any](b *bolt.Bucket, key string) (T, error) {
	var out T
	raw := b.Get([]byte(key))
	if raw == nil {
		return out, ErrNotFound
	}
	err := json.Unmarshal(raw, &out)
	return out, err
}

func listAll[T any](b *bolt.Bucket, fn func(T) bool) ([]T, error) {
	out := []T{}
	err := b.ForEach(func(k, v []byte) error {
		var item T
		if err := json.Unmarshal(v, &item); err != nil {
			return nil // 跳过损坏记录而不是让整个列表失败
		}
		if fn == nil || fn(item) {
			out = append(out, item)
		}
		return nil
	})
	return out, err
}

// ---------- Channels ----------

func (s *Store) ListChannels() ([]Channel, error) {
	var out []Channel
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		out, err = listAll[Channel](tx.Bucket(bChannels), nil)
		return err
	})
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, err
}

func (s *Store) GetChannel(id string) (Channel, error) {
	var out Channel
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		out, err = get[Channel](tx.Bucket(bChannels), id)
		return err
	})
	return out, err
}

func (s *Store) SaveChannel(c Channel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		return put(tx.Bucket(bChannels), c.ID, c)
	})
}

// CreateChannel 只在 ID 未被占用时写入，已存在时返回 ErrConflict。
// 新建渠道走这里而不是 SaveChannel：后者是 upsert，会把同名渠道整条覆盖掉。
// 存在性检查和写入在同一个写事务里完成，并发创建同一个 ID 也只有一个能成功。
func (s *Store) CreateChannel(c Channel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bChannels)
		if b.Get([]byte(c.ID)) != nil {
			return ErrConflict
		}
		return put(b, c.ID, c)
	})
}

func (s *Store) DeleteChannel(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bChannels).Delete([]byte(id))
	})
}

// ---------- Providers ----------

func (s *Store) ListProviders() ([]Provider, error) {
	var out []Provider
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		out, err = listAll[Provider](tx.Bucket(bProviders), nil)
		return err
	})
	sort.Slice(out, func(i, j int) bool {
		// 内置提供商始终排在前面，保持默认顺序；自定义提供商按创建/排序值排在后面。
		if out[i].Builtin != out[j].Builtin {
			return out[i].Builtin
		}
		if out[i].Sort != out[j].Sort {
			return out[i].Sort < out[j].Sort
		}
		return out[i].CreatedAt < out[j].CreatedAt
	})
	return out, err
}

func (s *Store) GetProvider(id string) (Provider, error) {
	var out Provider
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		out, err = get[Provider](tx.Bucket(bProviders), id)
		return err
	})
	return out, err
}

func (s *Store) SaveProvider(p Provider) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		return put(tx.Bucket(bProviders), p.ID, p)
	})
}

func (s *Store) DeleteProvider(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bProviders).Delete([]byte(id))
	})
}

// ---------- Models ----------

func (s *Store) ListModels() ([]Model, error) {
	var out []Model
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		out, err = listAll[Model](tx.Bucket(bModels), nil)
		return err
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type == ModelTypeCustom // 自定义模型排在前面
		}
		return out[i].CreatedAt < out[j].CreatedAt
	})
	return out, err
}

func (s *Store) GetModel(id string) (Model, error) {
	var out Model
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		out, err = get[Model](tx.Bucket(bModels), id)
		return err
	})
	return out, err
}

func (s *Store) SaveModel(m Model) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		return put(tx.Bucket(bModels), m.ID, m)
	})
}

func (s *Store) DeleteModel(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bModels).Delete([]byte(id))
	})
}

// SaveModels 批量写入（添加模型时使用），整体一个事务。
func (s *Store) SaveModels(ms []Model) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bModels)
		for _, m := range ms {
			if err := put(b, m.ID, m); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteModels 批量删除。
func (s *Store) DeleteModels(ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bModels)
		for _, id := range ids {
			if err := b.Delete([]byte(id)); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---------- Tokens ----------

func (s *Store) ListTokens() ([]Token, error) {
	var out []Token
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		out, err = listAll[Token](tx.Bucket(bTokens), nil)
		return err
	})
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, err
}

func (s *Store) GetToken(id string) (Token, error) {
	var out Token
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		out, err = get[Token](tx.Bucket(bTokens), id)
		return err
	})
	return out, err
}

func (s *Store) FindTokenByKey(key string) (Token, error) {
	var out Token
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bTokens).ForEach(func(k, v []byte) error {
			var t Token
			if err := json.Unmarshal(v, &t); err != nil {
				return nil
			}
			if t.Key == key {
				out = t
				return errStop
			}
			return nil
		})
	})
	if errors.Is(err, errStop) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if out.ID == "" {
		return out, ErrNotFound
	}
	return out, nil
}

var errStop = errors.New("stop")

// SaveToken 保存令牌，并在同一写事务里保证密钥不会被其他令牌占用。
func (s *Store) SaveToken(t Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bTokens)
		if t.Key != "" {
			err := b.ForEach(func(k, v []byte) error {
				if string(k) == t.ID {
					return nil
				}
				var existing Token
				if err := json.Unmarshal(v, &existing); err != nil {
					return nil
				}
				if existing.Key == t.Key {
					return ErrConflict
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		return put(b, t.ID, t)
	})
}

func (s *Store) DeleteToken(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bTokens).Delete([]byte(id))
	})
}

// AddTokenUsage 累加令牌的已用额度。
func (s *Store) AddTokenUsage(id string, tokens int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bTokens)
		t, err := get[Token](b, id)
		if err != nil {
			return nil
		}
		t.UsedQuota += tokens
		t.LastUsedAt = time.Now().UnixMilli()
		return put(b, t.ID, t)
	})
}

// ---------- Logs ----------
// 日志按时间倒序写入：key = 反序时间戳(8字节) + id，这样正序遍历就是最新的在前。

func logKey(t time.Time, id string) []byte {
	rev := uint64(^uint64(t.UnixMilli())) // 取反实现倒序
	key := make([]byte, 8+len(id))
	binary.BigEndian.PutUint64(key[:8], rev)
	copy(key[8:], id)
	return key
}

func (s *Store) AppendLog(l Log) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		data, err := json.Marshal(l)
		if err != nil {
			return err
		}
		return tx.Bucket(bLogs).Put(logKey(time.UnixMilli(l.Time), l.ID), data)
	})
}

// QueryLogs 返回过滤后的日志和总数。before 为游标（毫秒时间戳），返回早于该时间的记录。
type LogFilter struct {
	TokenID   string
	ModelID   string
	ChannelID string
	// Status 按结果过滤："success" 只看成功，"error" 只看失败，
	// "retry" 只看发生过重试的请求（不区分最终结果），空表示全部。
	Status    string
	OnlyError bool // 兼容旧参数，等价于 Status == "error"
	Start     int64
	End       int64
	Limit     int
	Offset    int
}

// logKeyTime 返回日志 key 里记录的毫秒时间戳。
func logKeyTime(k []byte) (int64, bool) {
	if len(k) < 8 {
		return 0, false
	}
	return int64(^binary.BigEndian.Uint64(k[:8])), true
}

// logTimeSeekKey 返回定位到「不晚于 ms」的第一条日志所需的游标 key。
func logTimeSeekKey(ms int64) []byte {
	k := make([]byte, 8)
	binary.BigEndian.PutUint64(k, ^uint64(ms))
	return k
}

func (s *Store) QueryLogs(f LogFilter) ([]Log, int, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	out := []Log{}
	total := 0
	// 有字段筛选时必须逐条反序列化判断；只有时间范围时可以直接读 key 上的时间戳。
	contentFilter := f.TokenID != "" || f.ModelID != "" || f.ChannelID != "" ||
		f.Status != "" || f.OnlyError
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bLogs)
		c := b.Cursor()
		// 日志按时间倒序存储，End 有值时直接 seek 到结束时间，跳过更新的一批。
		seekEnd := func() ([]byte, []byte) {
			if f.End > 0 {
				return c.Seek(logTimeSeekKey(f.End))
			}
			return c.First()
		}

		if !contentFilter {
			if f.Start <= 0 && f.End <= 0 {
				// 全部时间：总数直接取 bucket 的 key 数，只反序列化需要展示的这几条。
				total = b.Stats().KeyN
				seen := 0
				for k, v := c.First(); k != nil && len(out) < f.Limit; k, v = c.Next() {
					if seen < f.Offset {
						seen++
						continue
					}
					var l Log
					if err := json.Unmarshal(v, &l); err == nil {
						out = append(out, l)
					}
					seen++
				}
				return nil
			}
			// 只有时间范围：统计时只读 key 上的时间戳，不逐条反序列化。
			k, v := seekEnd()
			idx := 0
			for ; k != nil; k, v = c.Next() {
				ts, ok := logKeyTime(k)
				if !ok {
					continue
				}
				if f.Start > 0 && ts < f.Start {
					break // 倒序存储，后面的只会更早
				}
				if idx >= f.Offset && len(out) < f.Limit {
					var l Log
					if err := json.Unmarshal(v, &l); err == nil {
						out = append(out, l)
					}
				}
				idx++
			}
			total = idx
			return nil
		}

		k, v := seekEnd()
		for ; k != nil; k, v = c.Next() {
			var l Log
			if err := json.Unmarshal(v, &l); err != nil {
				continue
			}
			if f.Start > 0 && l.Time < f.Start {
				break // 倒序存储，后面的只会更早
			}
			if f.TokenID != "" && l.TokenID != f.TokenID {
				continue
			}
			if f.ModelID != "" && l.ModelID != f.ModelID {
				continue
			}
			if f.ChannelID != "" && l.ChannelID != f.ChannelID {
				continue
			}
			// 失败的定义与统计口径一致，见 Log.Failed：状态码 >= 400、或响应
			// 中途出错；客户端取消与「覆写为正文」按成功算。
			failed := l.Failed()
			if (f.Status == "error" || f.OnlyError) && !failed {
				continue
			}
			if f.Status == "success" && failed {
				continue
			}
			// 重试是独立维度：最终成功和最终失败都可能重试过。
			if f.Status == "retry" && l.Retries <= 0 {
				continue
			}
			total++
			if total <= f.Offset {
				continue
			}
			if len(out) < f.Limit {
				out = append(out, l)
			}
		}
		return nil
	})
	return out, total, err
}

// QueryLogFacets 统计 [start, end] 内日志出现过的模型 / 渠道 / 密钥，供日志页
// 的筛选下拉使用。start <= 0 表示不限起始时间，end <= 0 表示不限结束时间。
// 日志按倒序时间写入，所以遇到第一条早于 start 的记录就可以停扫。
func (s *Store) QueryLogFacets(start, end int64) (LogFacets, error) {
	out := LogFacets{Models: []LogFacet{}, Channels: []LogFacet{}, Tokens: []LogFacet{}}
	models := make(map[string]*LogFacet)
	channels := make(map[string]*LogFacet)
	tokens := make(map[string]*LogFacet)
	add := func(m map[string]*LogFacet, id, name string) {
		if id == "" {
			return
		}
		if f, ok := m[id]; ok {
			f.Count++
			if f.Name == "" {
				f.Name = name
			}
			return
		}
		m[id] = &LogFacet{ID: id, Name: name, Count: 1}
	}
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bLogs).Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var l Log
			if err := json.Unmarshal(v, &l); err != nil {
				continue
			}
			if start > 0 && l.Time < start {
				break // 倒序写入，后面的只会更早
			}
			if end > 0 && l.Time > end {
				continue
			}
			add(models, l.ModelID, "")
			add(channels, l.ChannelID, l.ChannelName)
			add(tokens, l.TokenID, l.TokenName)
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	// 用得多的排前面，同频次按 ID 升序，保证每次渲染顺序稳定。
	flatten := func(m map[string]*LogFacet) []LogFacet {
		list := make([]LogFacet, 0, len(m))
		for _, f := range m {
			list = append(list, *f)
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].Count != list[j].Count {
				return list[i].Count > list[j].Count
			}
			return list[i].ID < list[j].ID
		})
		return list
	}
	out.Models = flatten(models)
	out.Channels = flatten(channels)
	out.Tokens = flatten(tokens)
	return out, nil
}

// PurgeLogsBefore 删除早于 ts 的日志。
func (s *Store) PurgeLogsBefore(ts int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	err := s.db.Update(func(tx *bolt.Tx) error {
		c := tx.Bucket(bLogs).Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var l Log
			if err := json.Unmarshal(v, &l); err != nil {
				c.Delete()
				continue
			}
			if l.Time < ts {
				if err := c.Delete(); err != nil {
					return err
				}
				removed++
			}
		}
		return nil
	})
	return removed, err
}

func (s *Store) CountLogs() (int, error) {
	n := 0
	err := s.db.View(func(tx *bolt.Tx) error {
		n = tx.Bucket(bLogs).Stats().KeyN
		return nil
	})
	return n, err
}

// ForEachLog 按存储顺序（最新的在前）遍历全部日志。
// 导出时用它流式写入文件，避免把大量日志一次性读进内存。
func (s *Store) ForEachLog(fn func(Log) error) error {
	return s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bLogs).ForEach(func(_, v []byte) error {
			var l Log
			if err := json.Unmarshal(v, &l); err != nil {
				return nil // 跳过损坏记录，不影响其余日志导出
			}
			return fn(l)
		})
	})
}

// ---------- Stats ----------

func hourKey(h int64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(h))
	return b
}

func hourOf(ms int64) int64 { return ms / 3600000 * 3600000 }

func ensureCounts(m map[string]int64) map[string]int64 {
	if m == nil {
		return map[string]int64{}
	}
	return m
}

func ensureModelStats(m map[string]ModelStat) map[string]ModelStat {
	if m == nil {
		return map[string]ModelStat{}
	}
	return m
}

func ensureChannelStats(m map[string]ChannelStat) map[string]ChannelStat {
	if m == nil {
		return map[string]ChannelStat{}
	}
	return m
}

// canonicalUpstreamModel 只改变统计归并键，不改变实际发给上游的模型名。
func canonicalUpstreamModel(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// upstreamDisplayName 用固定的字典序选一种原始写法，避免回填顺序或map遍历
// 顺序让同一个归并模型的展示名来回变化。
func upstreamDisplayName(current, candidate string) string {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return current
	}
	if current == "" || candidate < current {
		return candidate
	}
	return current
}

// addModelStat 累计单个模型 / 渠道的指标，口径与整体小时统计一致。
func addModelStat(ms *ModelStat, l Log, failed bool) {
	ms.Requests++
	if failed {
		ms.Errors++
	}
	ms.PromptTokens += int64(l.PromptTokens)
	ms.CompletionTokens += int64(l.CompletionTokens)
	ms.TotalTokens += int64(l.TotalTokens)
	if !failed {
		ms.LatencySum += l.LatencyMs
	}
	if l.TokensPerSec > 0 && l.FirstByteMs > 0 && l.LatencyMs > 0 {
		ms.SpeedCount++
		ms.SpeedSum += l.TokensPerSec
		ms.SpeedLatencySum += l.LatencyMs
		ms.SpeedFirstByteSum += l.FirstByteMs
	}
}

// addChannelStat 把最终路由记到渠道及其上游模型下。Attempts 只用于展示重试
// 过程，不在此重复累计，否则一次调用的 Token 会被多个尝试重复计算。
func (b *Bucket) addChannelStat(l Log, failed bool) {
	if l.ChannelID == "" {
		return
	}
	b.ChannelStats = ensureChannelStats(b.ChannelStats)
	cs := b.ChannelStats[l.ChannelID]
	if cs.Name == "" {
		cs.Name = l.ChannelName
	}
	addModelStat(&cs.ModelStat, l, failed)
	if cs.Models == nil {
		cs.Models = map[string]UpstreamModelStat{}
	}
	key := canonicalUpstreamModel(l.UpstreamModel)
	us := cs.Models[key]
	us.Name = upstreamDisplayName(us.Name, l.UpstreamModel)
	addModelStat(&us.ModelStat, l, failed)
	cs.Models[key] = us
	b.ChannelStats[l.ChannelID] = cs
}

// RecordStat 把一次请求计入小时桶。
func (s *Store) RecordStat(l Log) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bStats)
		h := hourOf(l.Time)
		var bk Bucket
		if raw := b.Get(hourKey(h)); raw != nil {
			_ = json.Unmarshal(raw, &bk)
		}
		bk.Hour = h
		bk.ModelStats = ensureModelStats(bk.ModelStats)
		bk.ChannelCounts = ensureCounts(bk.ChannelCounts)
		bk.TokenCounts = ensureCounts(bk.TokenCounts)
		bk.TokenTokens = ensureCounts(bk.TokenTokens)
		// 早期版本把按模型的请求数、失败数写在 ModelCounts / ModelErrors 里，
		// 现在统一记进 ModelStats。老桶在第一次被写入时顺手迁移一次，
		// 迁移前后的数据不会被重复累加。
		if len(bk.ModelStats) == 0 && len(bk.ModelCounts) > 0 {
			bk.ModelStats = make(map[string]ModelStat, len(bk.ModelCounts))
			for name, c := range bk.ModelCounts {
				bk.ModelStats[name] = ModelStat{Requests: c, Errors: bk.ModelErrors[name]}
			}
		}
		bk.ModelCounts = nil
		bk.ModelErrors = nil
		bk.Requests++
		failed := l.Failed()
		if failed {
			bk.Errors++
		}
		bk.PromptTokens += int64(l.PromptTokens)
		bk.CompletionTokens += int64(l.CompletionTokens)
		bk.TotalTokens += int64(l.TotalTokens)
		// 平均耗时只统计成功请求：失败请求往往几毫秒就返回，
		// 混进分母会把平均耗时拉得虚低，也容易被垃圾请求刷动。
		if !failed {
			bk.LatencySum += l.LatencyMs
		}
		// 平均速度只统计首字、总耗时、速度三项都有的记录
		if l.TokensPerSec > 0 && l.FirstByteMs > 0 && l.LatencyMs > 0 {
			bk.SpeedCount++
			bk.SpeedSum += l.TokensPerSec
			bk.SpeedLatencySum += l.LatencyMs
			bk.SpeedFirstByteSum += l.FirstByteMs
		}
		if l.ModelID != "" {
			ms := bk.ModelStats[l.ModelID]
			addModelStat(&ms, l, failed)
			bk.ModelStats[l.ModelID] = ms
		}
		if l.ChannelID != "" {
			bk.ChannelCounts[l.ChannelID]++
			bk.addChannelStat(l, failed)
		}
		if l.TokenID != "" {
			bk.TokenCounts[l.TokenName]++
			bk.TokenTokens[l.TokenName] += int64(l.TotalTokens)
		}
		data, err := json.Marshal(bk)
		if err != nil {
			return err
		}
		return b.Put(hourKey(h), data)
	})
}

const statsDetailsBackfillVersion = "stats_details_backfill_v2"

// backfillStatsDetails 为升级前的小时桶补一次渠道 × 上游模型分项和按密钥的 Token 汇总。
// v2 在 v1 的渠道分项之外增加了 TokenTokens，老库升级时同一次扫日志补齐。
// 只写新增的补充字段，不重算原有指标，因此不会把历史请求和 Token 再加一遍。
// 整个回填与完成标记在同一个事务里，启动中断后下次可以安全重试。
func (s *Store) backfillStatsDetails() error {
	return s.db.Update(func(tx *bolt.Tx) error {
		meta := tx.Bucket(bMeta)
		if string(meta.Get([]byte(statsDetailsBackfillVersion))) == "1" {
			return nil
		}
		stats := tx.Bucket(bStats)
		logs := tx.Bucket(bLogs).Cursor()

		var pending Bucket
		var pendingHour int64
		hasPending := false
		flush := func() error {
			if !hasPending {
				return nil
			}
			raw := stats.Get(hourKey(pendingHour))
			if raw != nil {
				var bk Bucket
				// 损坏的旧桶仍按原有查询惯例跳过。
				if err := json.Unmarshal(raw, &bk); err == nil {
					changed := false
					// 已有分项的桶不重复回填，免得把同一条日志累加两次。
					if bk.ChannelStats == nil && len(pending.ChannelStats) > 0 {
						bk.ChannelStats = pending.ChannelStats
						changed = true
					}
					// TokenTokens 为 nil 说明这个桶是 v2 之前写的，按日志补上；
					// v2 起每次 RecordStat 都会初始化成（可能为空的）map。
					if bk.TokenTokens == nil && len(pending.TokenTokens) > 0 {
						bk.TokenTokens = pending.TokenTokens
						changed = true
					}
					if changed {
						data, err := json.Marshal(bk)
						if err != nil {
							return err
						}
						if err := stats.Put(hourKey(pendingHour), data); err != nil {
							return err
						}
					}
				}
			}
			pending = Bucket{}
			hasPending = false
			return nil
		}

		for k, v := logs.First(); k != nil; k, v = logs.Next() {
			var l Log
			if err := json.Unmarshal(v, &l); err != nil {
				continue
			}
			// Server.record 对这些日志本来就不写统计；渠道测试也只留日志。
			if l.StatusCode == 400 || l.Source == LogSourceTest {
				continue
			}
			if l.ChannelID == "" && l.TokenID == "" {
				continue
			}
			h := hourOf(l.Time)
			if hasPending && h != pendingHour {
				if err := flush(); err != nil {
					return err
				}
			}
			if !hasPending {
				pendingHour = h
				pending = Bucket{Hour: h}
				hasPending = true
			}
			pending.addChannelStat(l, l.Failed())
			if l.TokenID != "" {
				if pending.TokenTokens == nil {
					pending.TokenTokens = map[string]int64{}
				}
				pending.TokenTokens[l.TokenName] += int64(l.TotalTokens)
			}
		}
		if err := flush(); err != nil {
			return err
		}
		return meta.Put([]byte(statsDetailsBackfillVersion), []byte("1"))
	})
}

// RangeStats 返回 [from, to] 之间的小时桶（毫秒时间戳）。
func (s *Store) RangeStats(from, to int64) ([]Bucket, error) {
	out := []Bucket{}
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bStats).Cursor()
		start := hourKey(hourOf(from))
		for k, v := c.Seek(start); k != nil; k, v = c.Next() {
			var bk Bucket
			if err := json.Unmarshal(v, &bk); err != nil {
				continue
			}
			if bk.Hour > to {
				break
			}
			out = append(out, bk)
		}
		return nil
	})
	return out, err
}

// EarliestStat 返回最早一个统计桶的时间（毫秒），没有数据时 ok 为 false。
// 看板的「全部」区间需要从这里起算。
func (s *Store) EarliestStat() (ms int64, ok bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		k, _ := tx.Bucket(bStats).Cursor().First()
		if len(k) != 8 {
			return nil
		}
		ms = int64(binary.BigEndian.Uint64(k))
		ok = true
		return nil
	})
	return ms, ok, err
}

// RecentModelStats 返回指定模型最近 limit 次调用的请求数与失败数。
// 日志按时间倒序存储，从最新一条往前扫；某个模型凑够 limit 条后就不再计入，
// 所有模型都凑齐时提前结束。maxScan 限制最多扫描的日志条数，避免模型很多
// 且长期没有调用时把整个日志桶翻一遍——此时按实际扫到的样本计算。
func (s *Store) RecentModelStats(modelIDs []string, limit, maxScan int) (map[string]ModelRecent, error) {
	out := make(map[string]ModelRecent, len(modelIDs))
	if limit <= 0 || len(modelIDs) == 0 {
		return out, nil
	}
	want := make(map[string]struct{}, len(modelIDs))
	for _, id := range modelIDs {
		if id != "" {
			want[id] = struct{}{}
		}
	}
	if len(want) == 0 {
		return out, nil
	}
	err := s.db.View(func(tx *bolt.Tx) error {
		scanned := 0
		c := tx.Bucket(bLogs).Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			if scanned >= maxScan || len(want) == 0 {
				break
			}
			scanned++
			var l Log
			if err := json.Unmarshal(v, &l); err != nil {
				continue
			}
			if _, ok := want[l.ModelID]; !ok {
				continue
			}
			// 400 属于调用方请求问题（含网关侧拒绝），不计入「近 N 次」
			// 成功率窗口，避免垃圾请求把某个模型的成功率刷低。
			if l.StatusCode == 400 {
				continue
			}
			r := out[l.ModelID]
			r.Requests++
			if l.Failed() {
				r.Errors++
			}
			out[l.ModelID] = r
			if r.Requests >= int64(limit) {
				delete(want, l.ModelID)
			}
		}
		return nil
	})
	return out, err
}

// PurgeStatsBefore 清理早于 ts 的统计桶，返回删除的小时桶数量。
func (s *Store) PurgeStatsBefore(ts int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	err := s.db.Update(func(tx *bolt.Tx) error {
		c := tx.Bucket(bStats).Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			if len(k) != 8 {
				continue
			}
			h := int64(binary.BigEndian.Uint64(k))
			if h < ts {
				if err := c.Delete(); err != nil {
					return err
				}
				removed++
			} else {
				break
			}
		}
		return nil
	})
	return removed, err
}

// ---------- Settings ----------

func (s *Store) GetSettings() (Settings, error) {
	var out Settings
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		out, err = get[Settings](tx.Bucket(bSettings), "main")
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return Settings{}, nil
	}
	if err != nil {
		return out, err
	}
	// 兼容 1.31.1 及以前按小时保存的阈值：换算成分钟并清空旧字段，
	// 否则升级后 24 小时会被当成 24 分钟，亲和刚设好就过期。
	if out.AffinityCleanupHours > 0 {
		if out.AffinityCleanupMinutes <= 0 {
			out.AffinityCleanupMinutes = out.AffinityCleanupHours * 60
		}
		out.AffinityCleanupHours = 0
		_ = s.SaveSettings(out)
	}
	return out, nil
}

func (s *Store) SaveSettings(st Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		return put(tx.Bucket(bSettings), "main", st)
	})
}

func (s *Store) GetMeta(key string) (string, error) {
	var out string
	err := s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bMeta).Get([]byte(key))
		if v == nil {
			return ErrNotFound
		}
		out = string(v)
		return nil
	})
	return out, err
}

func (s *Store) SetMeta(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bMeta).Put([]byte(key), []byte(value))
	})
}

// ---------- 便捷查询 ----------

// ChannelModelIDs 返回所有渠道派生出的渠道模型 ID。
func (s *Store) ChannelModelIDs() (map[string]ChannelModel, error) {
	chans, err := s.ListChannels()
	if err != nil {
		return nil, err
	}
	out := map[string]ChannelModel{}
	for _, c := range chans {
		for _, m := range c.Models {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}
			cm := NewChannelModel(c.ID, m)
			out[cm.ID] = cm
		}
	}
	return out, nil
}

// ModelRouteRefs 返回引用了某个渠道模型的所有自定义模型 ID。
func (s *Store) ModelRouteRefs(channelID, upstream string) ([]string, error) {
	models, err := s.ListModels()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range models {
		if m.Type != ModelTypeCustom {
			continue
		}
		for _, r := range m.Routes {
			if r.ChannelID == channelID && r.Upstream == upstream {
				out = append(out, m.ID)
				break
			}
		}
	}
	return out, nil
}

// ChannelModelRefs 返回直接引用某个渠道模型（作为渠道模型配置）的模型 ID。
func (s *Store) ChannelModelRefs(channelID, upstream string) ([]string, error) {
	models, err := s.ListModels()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range models {
		if m.Type == ModelTypeChannel && m.ChannelID == channelID && m.Upstream == upstream {
			out = append(out, m.ID)
		}
	}
	return out, nil
}

func (s *Store) Stats() (map[string]int, error) {
	out := map[string]int{}
	err := s.db.View(func(tx *bolt.Tx) error {
		out["channels"] = tx.Bucket(bChannels).Stats().KeyN
		out["models"] = tx.Bucket(bModels).Stats().KeyN
		out["tokens"] = tx.Bucket(bTokens).Stats().KeyN
		out["logs"] = tx.Bucket(bLogs).Stats().KeyN
		return nil
	})
	return out, err
}

func (s *Store) String() string { return fmt.Sprintf("store(%s)", s.db.Path()) }
