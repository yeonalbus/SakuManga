package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"SakuManga/internal/models"

	"gorm.io/gorm"
)

// ─────────────────────────────────────────────────────────────
// 本地漫画 Tag 维护系统
//
// 双轨三态模型：
//   - OnlineTags         E站官方 tag（每日刷新覆盖）
//   - OfflineAddTags     本地新增 tag（用户客制化）
//   - OfflineRemoveTags  本地删除的 online tag（刷新时略过）
//
// 展示规则：   展示 = (Online ∪ OfflineAdd) − OfflineRemove
// 刷新规则：   新 OnlineTags 中处于 OfflineRemoveTags 的 tag 不恢复
// ─────────────────────────────────────────────────────────────

// 系统本地时区（Round9-时区统一：调度基准与计算机时间一致，随系统时区/DST 自动变化）
var tagMaintainLoc = time.Local

// ─── 在线搜索 f_search 自动修正开关（默认开启） ───
// EHService 为无状态空结构体（不持 DB），因此用包级原子缓存承载该全局开关，
// 由 Load/SaveTagMaintainSetting 在读写时同步，FetchGalleryList 内部仅读取。
// 用指针承载：atomic.Bool 含 noCopy 标记，值拷贝会触发 go vet「copies lock value」告警。
var fSearchAutoCorrect = new(atomic.Bool)

func init() {
	fSearchAutoCorrect.Store(true) // 默认开启（未初始化/首次启动）
}

// SetFSearchAutoCorrect 更新 f_search 自动修正开关缓存
func SetFSearchAutoCorrect(v bool) { fSearchAutoCorrect.Store(v) }

// FSearchAutoCorrectEnabled 读取 f_search 自动修正开关（未初始化时默认开启）
func FSearchAutoCorrectEnabled() bool { return fSearchAutoCorrect.Load() }

// TagMaintainProgress 刷新任务进度（供界面轮询）
type TagMaintainProgress struct {
	Status    string `json:"status"`    // idle | running | success | error
	Type      string `json:"type"`      // refresh
	Done      int    `json:"done"`      // 已处理数
	Total     int    `json:"total"`     // 总数
	Updated   int    `json:"updated"`   // 实际变更数
	Failed    int    `json:"failed"`    // 失败数
	NoTags    int    `json:"noTags"`    // 无 tags 跳过数
	Message   string `json:"message"`   // 最近提示
	StartedAt int64  `json:"startedAt"` // 开始时间戳(ms)
}

const (
	defaultTagBatchInterval = 3 * time.Second
	maxConsecutiveBatchErr  = 3
)

// TagMaintainService 双轨 Tag 维护服务
type TagMaintainService struct {
	db        *gorm.DB
	ehService *EHService

	// 测试可注入钩子与批次间隔（生产由 NewTagMaintainService 初始化）
	gdataBatchFn  func(account *models.AccountSetting, refs []GDataGalleryRef, setting *models.EHSetting) ([]GDataItem, error)
	batchInterval time.Duration

	mu       sync.Mutex
	progress TagMaintainProgress
	running  bool
}

// NewTagMaintainService 构造 Tag 维护服务
func NewTagMaintainService(db *gorm.DB, ehService *EHService) *TagMaintainService {
	return &TagMaintainService{
		db:            db,
		ehService:     ehService,
		batchInterval: defaultTagBatchInterval,
		progress:      TagMaintainProgress{Status: "idle"},
	}
}

// GetProgress 返回当前进度副本（线程安全）
func (s *TagMaintainService) GetProgress() TagMaintainProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.progress
}

// IsRunning 是否正在执行
func (s *TagMaintainService) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

func (s *TagMaintainService) setProgress(p TagMaintainProgress) {
	s.mu.Lock()
	s.progress = p
	s.mu.Unlock()
}

func (s *TagMaintainService) beginRun(typ string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return false
	}
	s.running = true
	s.progress = TagMaintainProgress{
		Status:    "running",
		Type:      typ,
		StartedAt: time.Now().UnixMilli(),
	}
	return true
}

func (s *TagMaintainService) endRun() {
	s.mu.Lock()
	s.running = false
	s.mu.Unlock()
}

// ─────────────────────────────────────────────────────────────
// 设置读写
// ─────────────────────────────────────────────────────────────

// LoadTagMaintainSetting 读取单例设置（不存在则创建默认值）
func LoadTagMaintainSetting(db *gorm.DB) *models.TagMaintainSetting {
	var setting models.TagMaintainSetting
	if err := db.First(&setting, 1).Error; err != nil {
		setting = models.TagMaintainSetting{
			ID:                       1,
			EnableDailyRefresh:       true,
			RefreshHour:              6,
			EnableFSearchAutoCorrect: true,
		}
		if err := db.Create(&setting).Error; err != nil {
			log.Printf("%s 初始化 TagMaintainSetting 失败: %v", dlErrTag, err)
		}
	}
	// 同步 f_search 自动修正开关到包级缓存
	SetFSearchAutoCorrect(setting.EnableFSearchAutoCorrect)
	return &setting
}

// SaveTagMaintainSetting 保存设置并返回最新值
func SaveTagMaintainSetting(db *gorm.DB, setting *models.TagMaintainSetting) (*models.TagMaintainSetting, error) {
	setting.ID = 1
	setting.UpdatedAt = time.Now()
	if err := db.Save(setting).Error; err != nil {
		return nil, err
	}
	// 同步 f_search 自动修正开关到包级缓存
	SetFSearchAutoCorrect(setting.EnableFSearchAutoCorrect)
	return setting, nil
}

// ─────────────────────────────────────────────────────────────
// Tag 集合工具
// ─────────────────────────────────────────────────────────────

// MarshalTagSlice JSON 序列化 tag 数组（统一入口，空则存 "[]"）
func MarshalTagSlice(tags []string) string {
	data, err := json.Marshal(tags)
	if err != nil {
		return "[]"
	}
	return string(data)
}

// UnmarshalTagSlice 解析 tag 数组字符串（兼容 JSON 数组与逗号分隔）
func UnmarshalTagSlice(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{}
	}
	var tags []string
	if strings.HasPrefix(raw, "[") {
		if err := json.Unmarshal([]byte(raw), &tags); err == nil {
			return normalizeTags(tags)
		}
		return []string{}
	}
	parts := strings.Split(raw, ",")
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			tags = append(tags, t)
		}
	}
	return normalizeTags(tags)
}

func normalizeTags(tags []string) []string {
	set := map[string]bool{}
	out := []string{}
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" || set[t] {
			continue
		}
		set[t] = true
		out = append(out, t)
	}
	return out
}

// MergeTags 展示规则：(online ∪ offlineAdd) − offlineRemove
func MergeTags(online, offlineAdd, offlineRemove []string) []string {
	removeSet := map[string]bool{}
	for _, r := range offlineRemove {
		removeSet[r] = true
	}
	merged := normalizeTags(append(append([]string{}, online...), offlineAdd...))
	out := []string{}
	for _, t := range merged {
		if !removeSet[t] {
			out = append(out, t)
		}
	}
	return out
}

// filterRemovedTags 刷新规则：剔除用户删除过的 online tag
func filterRemovedTags(newOnline, offlineRemove []string) []string {
	removeSet := map[string]bool{}
	for _, r := range offlineRemove {
		removeSet[r] = true
	}
	out := []string{}
	for _, t := range newOnline {
		if !removeSet[t] {
			out = append(out, t)
		}
	}
	return out
}

// ─────────────────────────────────────────────────────────────
// 每日 Tag 刷新
// ─────────────────────────────────────────────────────────────

// TagRefreshResult 单次刷新结果
type TagRefreshResult struct {
	Total               int     `json:"total"`               // 参与刷新的漫画数（含 gid）
	Skipped             int     `json:"skipped"`             // 跳过（无 gid / 拉取失败）
	Updated             int     `json:"updated"`             // tag 有变更的漫画数
	Unchanged           int     `json:"unchanged"`           // 无变更
	PublishedBackfilled int     `json:"publishedBackfilled"` // 本次补写的发布时间数量（问题2：从 E 站详情 Posted 回填）
	ElapsedSec          float64 `json:"elapsedSec"`          // 耗时(秒)
}

// calcNextTagRefreshAt 根据本次是否发生变化、本子老化状态与发布时间计算下次刷新时间戳与连续无变化计数。
// 复用模型现有 AgedStatus 与 PublishedAt，不额外维护第二套老化字段。
func calcNextTagRefreshAt(c *models.OfflineComic, changed bool, now time.Time) (int64, int) {
	var baseDays int
	var newStreak int

	if changed {
		newStreak = 0
		baseDays = 1
	} else {
		newStreak = c.TagUnchangedStreak + 1
		var ladder []int
		switch {
		case c.AgedStatus || (c.PublishedAt != nil && now.Sub(*c.PublishedAt) > 365*24*time.Hour):
			ladder = []int{30, 60, 90}
		case c.PublishedAt != nil && now.Sub(*c.PublishedAt) > 30*24*time.Hour:
			ladder = []int{7, 14, 30, 60}
		default:
			ladder = []int{1, 3, 7, 14, 30}
		}
		idx := newStreak - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(ladder) {
			idx = len(ladder) - 1
		}
		baseDays = ladder[idx]
	}

	// 按 GID/ID 确定性打散 ±10%（小时粒度），避免同批导入本子在同一天集中到期
	baseHours := baseDays * 24
	jitterHours := 0
	if jitterRange := baseHours / 10; jitterRange > 0 {
		h := fnv.New32a()
		seed := c.GID
		if seed == "" {
			seed = c.ID
		}
		_, _ = h.Write([]byte(seed))
		jitterHours = int(h.Sum32()%uint32(2*jitterRange+1)) - jitterRange
	}
	nextAt := now.Add(time.Duration(baseHours+jitterHours) * time.Hour).UnixMilli()
	return nextAt, newStreak
}

// RefreshAllTags 联网刷新到期的含 gid 漫画 OnlineTags（兼容旧调用与每日定时调度）
func (s *TagMaintainService) RefreshAllTags() (*TagRefreshResult, error) {
	return s.RefreshTags(false)
}

// RefreshTags 联网批量刷新含 gid 漫画的 OnlineTags。
// forceAll=false 仅刷新到期本子；forceAll=true 忽略冷却全量刷新（仍跳过 FileMissing 与 RemovedStatus）。
func (s *TagMaintainService) RefreshTags(forceAll bool) (*TagRefreshResult, error) {
	if !s.beginRun("refresh") {
		return nil, fmt.Errorf("已有 Tag 维护任务正在执行，请稍后再试")
	}
	defer s.endRun()
	result, err := s.refreshTagsLocked(forceAll)
	// 仅在本次有实际 tag 变更时异步重建 XP 词云
	if err == nil && result != nil && result.Updated > 0 {
		XpRebuildAsync("Tag 刷新")
	}
	return result, err
}

func (s *TagMaintainService) fetchGDataBatch(account *models.AccountSetting, refs []GDataGalleryRef, setting *models.EHSetting) ([]GDataItem, error) {
	if s.gdataBatchFn != nil {
		return s.gdataBatchFn(account, refs, setting)
	}
	if s.ehService == nil {
		return nil, fmt.Errorf("EHService 未初始化")
	}
	return s.ehService.FetchGalleryGDataBatch(account, refs, setting)
}

// refreshTagsLocked 实际批量刷新逻辑（调用方须持有 running 锁）
func (s *TagMaintainService) refreshTagsLocked(forceAll bool) (*TagRefreshResult, error) {
	start := time.Now()
	nowMs := start.UnixMilli()
	result := &TagRefreshResult{}

	account := LoadAdminAccount(s.db)
	if account.IPBMemberID == "" {
		s.setProgress(TagMaintainProgress{Status: "error", Type: "refresh", Message: "请先绑定并保存 E 站账户凭证"})
		return nil, fmt.Errorf("请先绑定并保存 E 站账户凭证")
	}
	ehSetting := loadEHSetting(s.db, LoadAdminUserID(s.db))

	query := s.db.Where("g_id != '' AND token != '' AND file_missing = ? AND removed_status = ?", false, false)
	if !forceAll {
		query = query.Where("next_tag_refresh_at = 0 OR next_tag_refresh_at <= ?", nowMs)
	}

	var comics []models.OfflineComic
	if err := query.Find(&comics).Error; err != nil {
		s.setProgress(TagMaintainProgress{Status: "error", Type: "refresh", Message: "读取离线漫画失败"})
		return nil, fmt.Errorf("读取离线漫画失败: %v", err)
	}

	result.Total = len(comics)
	if len(comics) == 0 {
		setting := LoadTagMaintainSetting(s.db)
		setting.LastDailyRunAt = nowMs
		_ = s.db.Model(setting).Update("last_daily_run_at", setting.LastDailyRunAt).Error
		s.setProgress(TagMaintainProgress{
			Status:    "success",
			Type:      "refresh",
			StartedAt: start.UnixMilli(),
			Message:   "暂无到期需要刷新的漫画",
		})
		return result, nil
	}

	modeLabel := "到期刷新"
	if forceAll {
		modeLabel = "全量刷新"
	}
	s.setProgress(TagMaintainProgress{
		Status:    "running",
		Type:      "refresh",
		Total:     len(comics),
		StartedAt: start.UnixMilli(),
		Message:   fmt.Sprintf("开始 %s（%d 本）…", modeLabel, len(comics)),
	})
	log.Printf("%s [tagm] 开始 Tag %s：共 %d 个到期/待查漫画（gdata 25合1）", dlLogTag, modeLabel, len(comics))

	consecutiveBatchErr := 0
	for batchStart := 0; batchStart < len(comics); batchStart += gdataMaxBatchSize {
		batchEnd := batchStart + gdataMaxBatchSize
		if batchEnd > len(comics) {
			batchEnd = len(comics)
		}
		batch := comics[batchStart:batchEnd]

		refs := make([]GDataGalleryRef, 0, len(batch))
		for i := range batch {
			refs = append(refs, GDataGalleryRef{
				GID:   strings.TrimSpace(batch[i].GID),
				Token: strings.TrimSpace(batch[i].Token),
			})
		}

		items, err := s.fetchGDataBatch(account, refs, ehSetting)
		if err != nil {
			var rateErr *ErrRateLimited
			var sessErr *ErrEHSession
			if errors.As(err, &rateErr) || errors.As(err, &sessErr) {
				msg := fmt.Sprintf("触发 E 站风控/会话异常，已安全中止（已处理 %d/%d）: %v", batchStart, result.Total, err)
				log.Printf("%s [tagm] %s", dlErrTag, msg)
				s.setProgress(TagMaintainProgress{
					Status:    "error",
					Type:      "refresh",
					Done:      batchStart,
					Total:     result.Total,
					Updated:   result.Updated,
					Failed:    result.Skipped,
					StartedAt: start.UnixMilli(),
					Message:   msg,
				})
				return result, err
			}

			consecutiveBatchErr++
			result.Skipped += len(batch)
			log.Printf("%s [tagm] 批次 %d-%d 拉取失败（连续 %d/%d）: %v", dlWarnTag, batchStart+1, batchEnd, consecutiveBatchErr, maxConsecutiveBatchErr, err)
			if consecutiveBatchErr >= maxConsecutiveBatchErr {
				msg := fmt.Sprintf("连续 %d 个批次拉取失败，已熔断中止（已处理 %d/%d）: %v", consecutiveBatchErr, batchEnd, result.Total, err)
				s.setProgress(TagMaintainProgress{
					Status:    "error",
					Type:      "refresh",
					Done:      batchEnd,
					Total:     result.Total,
					Updated:   result.Updated,
					Failed:    result.Skipped,
					StartedAt: start.UnixMilli(),
					Message:   msg,
				})
				return result, err
			}
			s.updateRunProgress(batchEnd, result, fmt.Sprintf("批次 %d-%d 失败，继续下一批…", batchStart+1, batchEnd))
			if batchEnd < len(comics) && s.batchInterval > 0 {
				time.Sleep(s.batchInterval)
			}
			continue
		}
		consecutiveBatchErr = 0

		itemByGID := make(map[string]GDataItem, len(items))
		for _, item := range items {
			if item.GID > 0 {
				itemByGID[strconv.FormatInt(item.GID, 10)] = item
			}
		}

		now := time.Now()
		nowUnixMs := now.UnixMilli()
		for i := range batch {
			c := &batch[i]
			item, ok := itemByGID[strings.TrimSpace(c.GID)]
			if !ok || item.Error != "" || item.Expunged {
				result.Skipped++
				continue
			}

			// 顺带回填社区评分与发布时间
			if r, parseErr := strconv.ParseFloat(strings.TrimSpace(item.Rating), 64); parseErr == nil && r > 0 {
				writeCommunityRating(s.db, c, r)
			}
			if c.PublishedAt == nil && item.Posted != "" {
				if sec, parseErr := strconv.ParseInt(strings.TrimSpace(item.Posted), 10, 64); parseErr == nil && sec > 0 {
					pt := time.Unix(sec, 0)
					if err := s.db.Model(c).Update("published_at", pt).Error; err != nil {
						log.Printf("%s [tagm] 漫画 %q 补写发布时间失败: %v", dlWarnTag, c.Title, err)
					} else {
						c.PublishedAt = &pt
						result.PublishedBackfilled++
					}
				}
			}

			// 空 tag 保护：接口返回空 tags 时绝不覆写已有 online_tags
			rawTags := normalizeTags(item.Tags)
			if len(rawTags) == 0 {
				s.incNoTags()
				result.Skipped++
				_ = s.db.Model(c).Update("last_tag_refresh_at", nowUnixMs).Error
				continue
			}

			offlineRemove := UnmarshalTagSlice(c.OfflineRemoveTags)
			newOnline := filterRemovedTags(rawTags, offlineRemove)
			if len(newOnline) == 0 && len(offlineRemove) == 0 {
				s.incNoTags()
				result.Skipped++
				continue
			}

			oldOnline := UnmarshalTagSlice(c.OnlineTags)
			changed := !sameTagSet(oldOnline, newOnline)
			nextAt, newStreak := calcNextTagRefreshAt(c, changed, now)

			c.LastTagRefreshAt = nowUnixMs
			c.TagUnchangedStreak = newStreak
			c.NextTagRefreshAt = nextAt

			if changed {
				c.OnlineTags = MarshalTagSlice(newOnline)
				c.TagRefreshCount++
				c.UpdatedAt = now
				if err := s.db.Model(c).Updates(map[string]interface{}{
					"online_tags":          c.OnlineTags,
					"last_tag_refresh_at":  c.LastTagRefreshAt,
					"tag_refresh_count":    c.TagRefreshCount,
					"tag_unchanged_streak": c.TagUnchangedStreak,
					"next_tag_refresh_at":  c.NextTagRefreshAt,
					"updated_at":           c.UpdatedAt,
				}).Error; err != nil {
					log.Printf("%s [tagm] 保存漫画 %s tag 刷新失败: %v", dlErrTag, c.ID, err)
					result.Skipped++
				} else {
					result.Updated++
				}
			} else {
				if err := s.db.Model(c).Updates(map[string]interface{}{
					"last_tag_refresh_at":  c.LastTagRefreshAt,
					"tag_unchanged_streak": c.TagUnchangedStreak,
					"next_tag_refresh_at":  c.NextTagRefreshAt,
				}).Error; err != nil {
					log.Printf("%s [tagm] 更新漫画 %s 冷却状态失败: %v", dlWarnTag, c.ID, err)
				}
				result.Unchanged++
			}
		}

		s.updateRunProgress(batchEnd, result, fmt.Sprintf("已处理 %d / %d 本…", batchEnd, result.Total))
		if batchEnd < len(comics) && s.batchInterval > 0 {
			time.Sleep(s.batchInterval)
		}
	}

	result.ElapsedSec = time.Since(start).Seconds()

	setting := LoadTagMaintainSetting(s.db)
	setting.LastDailyRunAt = time.Now().UnixMilli()
	_ = s.db.Model(setting).Update("last_daily_run_at", setting.LastDailyRunAt).Error

	noTagsCount := s.GetProgress().NoTags
	msg := fmt.Sprintf("刷新完成：更新 %d，无变化 %d，跳过 %d（空tag %d），补写发布时间 %d",
		result.Updated, result.Unchanged, result.Skipped, noTagsCount, result.PublishedBackfilled)
	s.setProgress(TagMaintainProgress{
		Status:    "success",
		Type:      "refresh",
		Done:      result.Total,
		Total:     result.Total,
		Updated:   result.Updated,
		Failed:    result.Skipped,
		NoTags:    noTagsCount,
		Message:   msg,
		StartedAt: start.UnixMilli(),
	})
	log.Printf("%s [tagm] %s，耗时 %.1fs", dlLogTag, msg, result.ElapsedSec)
	return result, nil
}

func (s *TagMaintainService) incNoTags() {
	s.mu.Lock()
	s.progress.NoTags++
	s.mu.Unlock()
}

func (s *TagMaintainService) updateRunProgress(done int, result *TagRefreshResult, message string) {
	s.mu.Lock()
	s.progress.Done = done
	s.progress.Updated = result.Updated
	s.progress.Failed = result.Skipped
	s.progress.Message = message
	s.mu.Unlock()
}

func sameTagSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := map[string]bool{}
	for _, x := range a {
		set[x] = true
	}
	for _, x := range b {
		if !set[x] {
			return false
		}
	}
	return true
}


// ─────────────────────────────────────────────────────────────
// 数据迁移：旧 Tags → OnlineTags
// ─────────────────────────────────────────────────────────────

// MigrateLegacyTags 将旧 Tags 字段迁移/自愈回填到 OnlineTags（OnlineTags 为空或 "[]" 时）。
// 排除用户主动删除过 tag 的记录（offline_remove_tags 非空），返回迁移的漫画数。
func MigrateLegacyTags(db *gorm.DB) (int, error) {
	var comics []models.OfflineComic
	if err := db.Find(&comics).Error; err != nil {
		return 0, err
	}
	migrated := 0
	for i := range comics {
		c := &comics[i]
		if len(UnmarshalTagSlice(c.OnlineTags)) > 0 {
			continue
		}
		if len(UnmarshalTagSlice(c.OfflineRemoveTags)) > 0 {
			continue
		}
		oldTags := UnmarshalTagSlice(c.Tags)
		if len(oldTags) == 0 {
			continue
		}
		c.OnlineTags = MarshalTagSlice(oldTags)
		if err := db.Model(c).Updates(map[string]interface{}{
			"online_tags":         c.OnlineTags,
			"next_tag_refresh_at": int64(0),
		}).Error; err != nil {
			log.Printf("%s [tagm] 迁移漫画 %s 旧 Tags 失败: %v", dlErrTag, c.ID, err)
			continue
		}
		migrated++
	}
	if migrated > 0 {
		log.Printf("%s [tagm] 数据迁移完成：%d 个漫画的旧 Tags 已回填到 OnlineTags", dlLogTag, migrated)
	}
	return migrated, nil
}

// ─────────────────────────────────────────────────────────────
// 单本 tag 编辑（落库）
// ─────────────────────────────────────────────────────────────

// EditComicTags 应用单本漫画的 tag 增删。
// addTags 加入 OfflineAddTags；若目标 tag 正处于 OfflineRemoveTags（被叉除的 online tag），
// 则视为「恢复」——从删除列表剔除（Round23：删除原生 tag 置灰可恢复）。
// removeTags 若属于 online 则记入 OfflineRemoveTags，否则从 OfflineAddTags 移除。
func (s *TagMaintainService) EditComicTags(comicID string, addTags, removeTags []string) error {
	var comic models.OfflineComic
	if err := s.db.First(&comic, "id = ?", comicID).Error; err != nil {
		return fmt.Errorf("找不到该漫画: %v", err)
	}

	online := UnmarshalTagSlice(comic.OnlineTags)
	add := UnmarshalTagSlice(comic.OfflineAddTags)
	remove := UnmarshalTagSlice(comic.OfflineRemoveTags)

	onlineSet := map[string]bool{}
	for _, t := range online {
		onlineSet[t] = true
	}
	removeSet := map[string]bool{}
	for _, t := range remove {
		removeSet[t] = true
	}

	// 1. 新增 tag → OfflineAddTags；若正处于删除列表 → 恢复（剔除，无需再入 add）
	for _, t := range normalizeTags(addTags) {
		if removeSet[t] {
			remove = filterOut(remove, []string{t})
			delete(removeSet, t)
			continue
		}
		if onlineSet[t] {
			continue // 已是 online tag，无需重复添加
		}
		if !contains(add, t) {
			add = append(add, t)
		}
	}

	// 2. 删除 tag
	// 2a. 新增列表里去掉被删除项
	add = filterOut(add, removeTags)
	// 2b. 属于 online 的 → 记入 OfflineRemoveTags
	for _, t := range normalizeTags(removeTags) {
		if onlineSet[t] && !removeSet[t] {
			remove = append(remove, t)
			removeSet[t] = true
		}
	}

	updates := map[string]interface{}{
		"offline_add_tags":    MarshalTagSlice(add),
		"offline_remove_tags": MarshalTagSlice(remove),
		"updated_at":          time.Now(),
	}
	return s.db.Model(&comic).Updates(updates).Error
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func filterOut(list, remove []string) []string {
	removeSet := map[string]bool{}
	for _, r := range remove {
		removeSet[r] = true
	}
	out := []string{}
	for _, x := range list {
		if !removeSet[x] {
			out = append(out, x)
		}
	}
	return out
}
