package services

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"SakuManga/internal/models"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

func setupTagMaintainTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
		NamingStrategy: schema.NamingStrategy{
			SingularTable: true,
		},
	})
	if err != nil {
		t.Fatalf("打开内存库失败: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("获取底层连接失败: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	if err := db.AutoMigrate(&models.OfflineComic{}, &models.TagMaintainSetting{}, &models.User{}, &models.EHSetting{}); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	// 创建默认 admin 凭证供 LoadAdminAccount 读取
	admin := models.User{
		Username:    "admin",
		Role:        RoleAdmin,
		IPBMemberID: "12345",
		IPBPassHash: "hash",
	}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatalf("创建测试管理员失败: %v", err)
	}
	return db
}

func TestCalcNextTagRefreshAt_Ladders(t *testing.T) {
	now := time.Date(2026, 12, 20, 6, 0, 0, 0, time.Local)

	// 1) 发生变更：无论之前 streak 多大，一律归 0 并 1 天左右后重查
	aged := &models.OfflineComic{ID: "c1", GID: "1001", AgedStatus: true, TagUnchangedStreak: 5}
	nextAt, streak := calcNextTagRefreshAt(aged, true, now)
	if streak != 0 {
		t.Fatalf("有变化时 streak 应归 0，实际 %d", streak)
	}
	days := time.UnixMilli(nextAt).Sub(now).Hours() / 24
	if days < 0.8 || days > 1.2 {
		t.Fatalf("有变化时冷却应约 1 天，实际 %.2f 天", days)
	}

	// 2) 新本无变化：1 -> 3 -> 7 -> 14 -> 30
	pubRecent := now.Add(-5 * 24 * time.Hour)
	recent := &models.OfflineComic{ID: "c2", GID: "1002", PublishedAt: &pubRecent}
	expectedRecent := []float64{1, 3, 7, 14, 30, 30}
	for i, exp := range expectedRecent {
		nextAt, streak = calcNextTagRefreshAt(recent, false, now)
		if streak != i+1 {
			t.Fatalf("第 %d 次无变化 streak 期望 %d，实际 %d", i+1, i+1, streak)
		}
		recent.TagUnchangedStreak = streak
		d := time.UnixMilli(nextAt).Sub(now).Hours() / 24
		if d < exp*0.85 || d > exp*1.15 {
			t.Fatalf("新本第 %d 次无变化冷却期望 ~%.0f 天，实际 %.2f 天", i+1, exp, d)
		}
	}

	// 3) 老本（AgedStatus=true）：30 -> 60 -> 90
	aged.TagUnchangedStreak = 0
	expectedAged := []float64{30, 60, 90, 90}
	for i, exp := range expectedAged {
		nextAt, streak = calcNextTagRefreshAt(aged, false, now)
		aged.TagUnchangedStreak = streak
		d := time.UnixMilli(nextAt).Sub(now).Hours() / 24
		if d < exp*0.85 || d > exp*1.15 {
			t.Fatalf("老本第 %d 次无变化冷却期望 ~%.0f 天，实际 %.2f 天", i+1, exp, d)
		}
	}
}

func TestRefreshTags_EmptyProtectionCooldownAndBackfill(t *testing.T) {
	db := setupTagMaintainTestDB(t)
	nowMs := time.Now().UnixMilli()
	futureMs := time.Now().Add(48 * time.Hour).UnixMilli()

	comics := []models.OfflineComic{
		{
			ID:         "c-empty",
			GID:        "101",
			Token:      "t101",
			Title:      "EmptyTagsShouldNotOverwrite",
			LocalPath:  "/test/c-empty",
			OnlineTags: `["artist:keep_me"]`,
			Tags:       `["artist:keep_me"]`,
		},
		{
			ID:         "c-update",
			GID:        "102",
			Token:      "t102",
			Title:      "NormalUpdate",
			LocalPath:  "/test/c-update",
			OnlineTags: `["artist:old"]`,
			Tags:       `["artist:old"]`,
		},
		{
			ID:               "c-cooldown",
			GID:              "103",
			Token:            "t103",
			Title:            "InCooldown",
			LocalPath:        "/test/c-cooldown",
			OnlineTags:       `["artist:cool"]`,
			NextTagRefreshAt: futureMs,
		},
		{
			ID:            "c-removed",
			GID:           "104",
			Token:         "t104",
			Title:         "RemovedGallery",
			LocalPath:     "/test/c-removed",
			OnlineTags:    `["artist:rem"]`,
			RemovedStatus: true,
		},
	}
	for i := range comics {
		if err := db.Create(&comics[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	var queriedGIDs []string
	svc := &TagMaintainService{
		db: db,
		gdataBatchFn: func(_ *models.AccountSetting, refs []GDataGalleryRef, _ *models.EHSetting) ([]GDataItem, error) {
			for _, r := range refs {
				queriedGIDs = append(queriedGIDs, r.GID)
			}
			return []GDataItem{
				{GID: 101, Token: "t101", Tags: []string{}}, // 空 tag
				{GID: 102, Token: "t102", Tags: []string{"artist:new", "language:chinese"}, Rating: "4.8", Posted: "1700000000"},
			}, nil
		},
	}

	res, err := svc.RefreshTags(false)
	if err != nil {
		t.Fatalf("刷新失败: %v", err)
	}
	if res.Total != 2 || len(queriedGIDs) != 2 {
		t.Fatalf("默认模式应仅查询 2 本到期且未移除漫画，实际 total=%d queried=%v", res.Total, queriedGIDs)
	}
	if res.Updated != 1 || res.Skipped != 1 || res.PublishedBackfilled != 1 {
		t.Fatalf("刷新统计异常: %+v", res)
	}
	if svc.GetProgress().NoTags != 1 {
		t.Fatalf("空 tag 计数应为 1，实际 %d", svc.GetProgress().NoTags)
	}

	// 验证 c-empty 未被覆盖
	var c1 models.OfflineComic
	db.First(&c1, "id = ?", "c-empty")
	if c1.OnlineTags != `["artist:keep_me"]` {
		t.Fatalf("空 tag 返回绝不能覆盖已有 online_tags，实际: %s", c1.OnlineTags)
	}

	// 验证 c-update 已更新且补写了发布时间/社区评分/冷却时间
	var c2 models.OfflineComic
	db.First(&c2, "id = ?", "c-update")
	if len(UnmarshalTagSlice(c2.OnlineTags)) != 2 || c2.PublishedAt == nil || c2.CommunityRating != 4.8 || c2.NextTagRefreshAt <= nowMs {
		t.Fatalf("c-update 更新字段不完整: %+v", c2)
	}

	// forceAll=true 应包含冷却中的 c-cooldown，但仍排除 removed_status=true 的 c-removed
	queriedGIDs = nil
	resForce, err := svc.RefreshTags(true)
	if err != nil {
		t.Fatalf("全量刷新失败: %v", err)
	}
	if resForce.Total != 3 || len(queriedGIDs) != 3 {
		t.Fatalf("forceAll=true 应查询 3 本（含冷却中，排除 removed），实际 total=%d queried=%v", resForce.Total, queriedGIDs)
	}
}

func TestRefreshTags_CircuitBreaker(t *testing.T) {
	t.Run("immediate abort on ErrRateLimited", func(t *testing.T) {
		db := setupTagMaintainTestDB(t)
		for i := 1; i <= 30; i++ {
			_ = db.Create(&models.OfflineComic{
				ID:         fmt.Sprintf("id-%d", i),
				GID:        fmt.Sprintf("%d", 2000+i),
				Token:      "tok",
				Title:      fmt.Sprintf("Comic %d", i),
				LocalPath:  fmt.Sprintf("/test/rate-%d", i),
				OnlineTags: `["artist:keep"]`,
			}).Error
		}
		calls := 0
		svc := &TagMaintainService{
			db: db,
			gdataBatchFn: func(_ *models.AccountSetting, _ []GDataGalleryRef, _ *models.EHSetting) ([]GDataItem, error) {
				calls++
				return nil, &ErrRateLimited{}
			},
		}
		_, err := svc.RefreshTags(false)
		var rateErr *ErrRateLimited
		if !errors.As(err, &rateErr) {
			t.Fatalf("期望返回 ErrRateLimited，实际: %v", err)
		}
		if calls != 1 {
			t.Fatalf("遇到限流应立即熔断，仅调用 1 批，实际调用 %d 批", calls)
		}
		if svc.GetProgress().Status != "error" {
			t.Fatalf("熔断后进度状态应为 error，实际 %s", svc.GetProgress().Status)
		}
	})

	t.Run("abort after 3 consecutive generic errors", func(t *testing.T) {
		db := setupTagMaintainTestDB(t)
		for i := 1; i <= 100; i++ {
			_ = db.Create(&models.OfflineComic{
				ID:         fmt.Sprintf("id-%d", i),
				GID:        fmt.Sprintf("%d", 3000+i),
				Token:      "tok",
				Title:      fmt.Sprintf("Comic %d", i),
				LocalPath:  fmt.Sprintf("/test/net-%d", i),
				OnlineTags: `["artist:keep"]`,
			}).Error
		}
		calls := 0
		svc := &TagMaintainService{
			db: db,
			gdataBatchFn: func(_ *models.AccountSetting, _ []GDataGalleryRef, _ *models.EHSetting) ([]GDataItem, error) {
				calls++
				return nil, fmt.Errorf("temporary network error")
			},
		}
		_, err := svc.RefreshTags(false)
		if err == nil {
			t.Fatal("连续 3 批失败应熔断返回错误")
		}
		if calls != 3 {
			t.Fatalf("连续 3 批失败熔断，期望调用 3 次，实际 %d 次", calls)
		}
	})
}

func TestMigrateLegacyTags_SelfHealEmptyOnlineTags(t *testing.T) {
	db := setupTagMaintainTestDB(t)
	_ = db.Create(&models.OfflineComic{
		ID:               "heal-empty-array",
		Title:            "WipedComic",
		LocalPath:        "/test/heal-empty-array",
		Tags:             `["language:chinese","artist:foo"]`,
		OnlineTags:       `[]`,
		NextTagRefreshAt: 9999999999999,
	}).Error
	_ = db.Create(&models.OfflineComic{
		ID:                "user-removed-all",
		Title:             "UserRemoved",
		LocalPath:         "/test/user-removed-all",
		Tags:              `["artist:bar"]`,
		OnlineTags:        `[]`,
		OfflineRemoveTags: `["artist:bar"]`,
	}).Error
	_ = db.Create(&models.OfflineComic{
		ID:         "already-ok",
		Title:      "AlreadyOK",
		LocalPath:  "/test/already-ok",
		Tags:       `["artist:old"]`,
		OnlineTags: `["artist:ok"]`,
	}).Error

	migrated, err := MigrateLegacyTags(db)
	if err != nil {
		t.Fatalf("MigrateLegacyTags 失败: %v", err)
	}
	if migrated != 1 {
		t.Fatalf("应仅自愈 1 本，实际 %d", migrated)
	}

	var healed models.OfflineComic
	db.First(&healed, "id = ?", "heal-empty-array")
	if len(UnmarshalTagSlice(healed.OnlineTags)) != 2 || healed.NextTagRefreshAt != 0 {
		t.Fatalf("heal-empty-array 回填结果不符: %+v", healed)
	}

	var removedAll models.OfflineComic
	db.First(&removedAll, "id = ?", "user-removed-all")
	if removedAll.OnlineTags != `[]` {
		t.Fatalf("用户主动删光的不应被回填: %s", removedAll.OnlineTags)
	}

	var okComic models.OfflineComic
	db.First(&okComic, "id = ?", "already-ok")
	if okComic.OnlineTags != `["artist:ok"]` {
		t.Fatalf("已有 online_tags 不应被覆盖: %s", okComic.OnlineTags)
	}
}
