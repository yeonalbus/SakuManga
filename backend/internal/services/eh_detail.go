package services

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"SakuManga/internal/models"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

// FetchGalleryDetail 请求并解析画廊详情页 (仅抓取 p=0 初始预览图与元数据)
func (s *EHService) FetchGalleryDetail(account *models.AccountSetting, gid, token string,setting *models.EHSetting) (*GalleryDetailResult, error) {
	client, err := s.BuildClient(account)
	if err != nil {
		return nil, err
	}

	baseURL := GetBaseURL(account, setting)

	detailURL := fmt.Sprintf("%s/g/%s/%s/?p=0", baseURL, gid, token)
	req, _ := http.NewRequest("GET", detailURL, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	
	// 🟢 关键：通过 Cookie 显式强制 ExHentai 返回大缩略图模式 (ts_l)
	req.AddCookie(&http.Cookie{Name: "inline_set", Value: "ts_l"})

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("获取画廊详情失败")
	}
	return parseGalleryDetailResponse(resp, gid, token, baseURL)
}

func parseGalleryDetailResponse(resp *http.Response, gid, token, baseURL string) (*GalleryDetailResult, error) {
	previewPages := make([]PreviewPageDTO, 0)
	comments := make([]CommentDTO, 0)

	if resp.StatusCode != 200 {
		body := readBodyLimited(resp)
		resp.Body.Close()
		if gErr := classifyUnavailableOrSession(body, resp.StatusCode); gErr != nil {
			return nil, gErr
		}
		return nil, fmt.Errorf("获取画廊详情失败（E 站返回 %d）", resp.StatusCode)
	}

	// 检查 Content-Type：Sad Panda 等风控响应会返回 HTTP 200 + image/gif 等非 HTML 类型
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); ct != "" &&
		!strings.Contains(ct, "text/html") && !strings.Contains(ct, "text/plain") {
		resp.Body.Close()
		return nil, &ErrEHSession{}
	}

	bodyBytes, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("读取画廊详情响应失败: %w", readErr)
	}

	// HTTP 200 同样可能返回 IP 临时封禁、登录页或已移除提示，需先于 HTML 解析拦截
	if gErr := classifyUnavailableOrSession(string(bodyBytes), resp.StatusCode); gErr != nil {
		return nil, gErr
	}

	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("解析 HTML 失败")
	}

	title := strings.TrimSpace(doc.Find("#gj").Text())
	if title == "" {
		title = strings.TrimSpace(doc.Find("#gn").Text())
	}
	subTitle := strings.TrimSpace(doc.Find("#gn").Text())
	if title == "" {
		return nil, fmt.Errorf("画廊详情页无效（未解析到标题，可能触发风控或页面结构异常）")
	}

	// 🟢 校验当前解析页面究竟是大图模式还是小图模式
	if doc.Find(".gdtm").Length() > 0 {
		log.Printf("[EH-WARN] 警告：画廊 [%s] 依然处于 gdtm (CSS雪花图) 模式，请检查 CookiePersist 是否生效！", gid)
	}
	if doc.Find(".gdtl").Length() == 0 {
		log.Printf("[EH-WARN] 画廊 [%s] 仍处于 gdtm (小图模式)，请检查 CookiePersist 是否生效", gid)
	}

	// ── 画廊关系解析（更新检测核心）：父画廊 / 子画廊 / 更新版 ──
	// 磁盘元数据（ametadata/ComicInfo.xml）不含这些关系，必须从在线详情页 HTML 提取（见 parseGalleryRelations）。
	parentGID, parentToken, newVersionGID, newVersionToken, children := parseGalleryRelations(doc)

	rawCover := extractCoverURL(doc.Find("#gd1"))
	proxiedCover := ""
	if rawCover != "" {
		proxiedCover = "/api/v1/comics/cover-proxy?url=" + url.QueryEscape(rawCover)
	}

	uploader := strings.TrimSpace(doc.Find("#gdn").Text())
	category := strings.TrimSpace(doc.Find("#gdc").Text())
	updatedAt := ""
	pageCount := 0

	doc.Find("#gdd tr").Each(func(i int, tr *goquery.Selection) {
		label := strings.TrimSpace(tr.Find("td.gdt1").Text())
		value := strings.TrimSpace(tr.Find("td.gdt2").Text())
		if strings.HasPrefix(label, "Posted:") {
			updatedAt = value
		} else if strings.HasPrefix(label, "Length:") {
			if matches := pageCountRegex.FindStringSubmatch(value); len(matches) > 1 {
				pageCount, _ = strconv.Atoi(matches[1])
			}
		}
	})

	rating := 0.0
	if ratingStr := strings.TrimSpace(doc.Find("#rating_label").Text()); ratingStr != "" {
		parts := strings.Split(ratingStr, ":")
		if len(parts) > 1 {
			rating, _ = strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		}
	}

	// 标签解析（Round46）：只取规范 tag（"|" 左侧）。
	// E-H 的 <a> 显示文本可能带 " | 别名/wiki 提示"（如 "japanese | definition revised please read the wiki"、
	// "cure answer | anna akechi"），而规范 tag 身份在 id/href/onclick 中；把显示文本当 key 会导致
	// 词典翻译全 miss、f_search 拼出 `ns:"key | alias$"` 搜不到内容。详见 parseGalleryTags。
	tags := parseGalleryTags(doc)

	doc.Find(".c1").Each(func(i int, s *goquery.Selection) {
		user := strings.TrimSpace(s.Find(".c3 a").First().Text())
		if user == "" {
			user = "匿名用户"
		}
		date := strings.TrimSpace(s.Find(".c3").Text())
		if dateMatches := dateRegex.FindString(date); dateMatches != "" {
			date = dateMatches
		}
		content := strings.TrimSpace(s.Find(".c6").Text())
		if content != "" {
			comments = append(comments, CommentDTO{
				ID:      int64(i + 1),
				User:    user,
				Date:    date,
				Content: content,
			})
		}
	})

	// 🟢 2. 仅解析第一页（p=0）的预览图切片，彻底剔除原本的 for 循环
	pageIdx := 1
	doc.Find("#gdt > div, #gdt > a").Each(func(_ int, s *goquery.Selection) {
		if dto, ok := parsePreviewTile(s, pageIdx, baseURL); ok {
			previewPages = append(previewPages, dto)
			pageIdx++
		}
	})
	// previewLinks := doc.Find("#gdt a[href*='/s/']")
	// if previewLinks.Length() == 0 {
	// 	previewLinks = doc.Find("#gdt > div")
	// 

	// 计算总预览页数
	maxPreviewPage := 1
	doc.Find("table.ptd td, table.ptt td, div.gtb td").Each(func(_ int, td *goquery.Selection) {
		if text := strings.TrimSpace(td.Text()); text != "" {
			if p, err := strconv.Atoi(text); err == nil && p > maxPreviewPage {
				maxPreviewPage = p
			}
		}
	})

	log.Printf("[EH-DETAIL-DEBUG] 成功抓取画廊 [%s] 首页 | 初始预览图: %d 张 | 总预览页数: %d | 社区评论: %d 条", gid, len(previewPages), maxPreviewPage, len(comments))
	isFav := false
	var favIdx *int

	favLink := doc.Find("#favoritelink")
	if favLink.Length() > 0 {
		favText := strings.TrimSpace(favLink.Text())

		// 🟢 关键修复：只要文本不包含 "Add to Favorites" 且非空，说明已经加入收藏
		if favText != "" && !strings.Contains(favText, "Add to Favorites") {
			isFav = true
			defaultIdx := 0
			favIdx = &defaultIdx

			// 1. 特殊情况：E 站默认 Favorite 0 的名称为 "Favorites"
			if favText == "Favorites" {
				i := 0
				favIdx = &i
			} else {
				// 2. 匹配 "Favorite 0" ~ "Favorite 9"
				for idx := 0; idx <= 9; idx++ {
					if strings.Contains(favText, fmt.Sprintf("Favorite %d", idx)) {
						i := idx
						favIdx = &i
						break
					}
				}
			}

			// 🟢 3. 颜色样式兜底：解析 inline style 里的颜色（E 站给每个 Fav 赋予了专属 color）
			if styleAttr, ok := favLink.Attr("style"); ok {
				if colorIdx := parseFavColorStyle(styleAttr); colorIdx >= 0 {
					favIdx = &colorIdx
				}
			}
		}
	}

	return &GalleryDetailResult{
		ID:               gid,
		Token:            token,
		ParentGID:        parentGID,
		ParentToken:      parentToken,
		NewVersionGID:    newVersionGID,
		NewVersionToken:  newVersionToken,
		Children:         children,
		Title:            title,
		SubTitle:         subTitle,
		CoverURL:         proxiedCover,
		Source:           "online",
		Category:         category,
		Uploader:         uploader,
		Rating:           rating,
		PageCount:        pageCount,
		UpdatedAt:        updatedAt,
		Tags:             tags,
		PreviewPages:     previewPages,
		Comments:         comments,
		IsFavorite:       isFav,
		FavIndex:         favIdx,
		MaxPreviewPage:   maxPreviewPage, // 💡 可以在 DTO 中新增此字段，方便前端感知总页数
	}, nil
}

// parseFavColorStyle 根据 #favoritelink 的 inline style 颜色识别 0 ~ 9 收藏夹
func parseFavColorStyle(style string) int {
	style = strings.ToLower(style)
	// E 站经典 0~9 收藏夹颜色映射
	colors := map[string]int{
		"#7f7f7f": 0, // Fav 0 (灰色)
		"#f00000": 1, // Fav 1 (红色)
		"#ff7800": 2, // Fav 2 (橙色)
		"#f0d000": 3, // Fav 3 (黄/金)
		"#cbb000": 3,
		"#00a000": 4, // Fav 4 (绿色)
		"#98e020": 5, // Fav 5 (浅绿/青)
		"#00a0c0": 5,
		"#00a0a0": 6, // Fav 6 (蓝色)
		"#0000f0": 6,
		"#a000a0": 7, // Fav 7 (紫色)
		"#505050": 8, // Fav 8 (深灰)
		"#f000a0": 9, // Fav 9 (粉红)
		"#000000": 9,
	}

	for hexColor, cat := range colors {
		if strings.Contains(style, hexColor) {
			return cat
		}
	}
	return -1
}

// ResolveGalleryToken 按 gid 请求 /g/{gid}/ 页面并解析 token（用于历史旧记录 token 兜底）。
// E 站对缺少 token 的链接会返回 "Key missing" 页面并给出带正确 token 的 /g/{gid}/{token}/ 链接。
func (s *EHService) ResolveGalleryToken(account *models.AccountSetting, gid string, setting *models.EHSetting) (string, error) {
	client, err := s.BuildClient(account)
	if err != nil {
		return "", err
	}
	baseURL := GetBaseURL(account, setting)
	pageURL := fmt.Sprintf("%s/g/%s/", baseURL, gid)
	req, _ := http.NewRequest("GET", pageURL, nil)
	req.Header.Set("User-Agent", ehReaderUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("获取画廊 token 失败")
	}
	if resp.StatusCode != 200 {
		body := readBodyLimited(resp)
		resp.Body.Close()
		if gErr := classifyGalleryUnavailable(body); gErr != nil {
			return "", gErr
		}
		return "", fmt.Errorf("获取画廊 token 失败（E 站返回 %d）", resp.StatusCode)
	}
	doc, err := goquery.NewDocumentFromReader(resp.Body)
	resp.Body.Close()
	if err != nil {
		return "", fmt.Errorf("解析画廊页面失败")
	}

	// 1) 首选：页面内任意 /g/{gid}/{token}/ 链接（missing-key 跳转页也会给出）
	var token string
	doc.Find("a[href*='/g/']").EachWithBreak(func(_ int, a *goquery.Selection) bool {
		href, _ := a.Attr("href")
		g, t := extractGIDTokenFromHref(href)
		if g == gid && t != "" {
			token = t
			return false
		}
		return true
	})
	if token != "" {
		return token, nil
	}

	// 2) 兜底：meta refresh 跳转 URL 中内嵌的 /g/{gid}/{token}/
	doc.Find("meta[http-equiv='refresh']").Each(func(_ int, m *goquery.Selection) {
		if content, ok := m.Attr("content"); ok && token == "" {
			if idx := strings.Index(content, "/g/"); idx >= 0 {
				g, t := extractGIDTokenFromHref(content[idx:])
				if g == gid && t != "" {
					token = t
				}
			}
		}
	})
	if token == "" {
		return "", fmt.Errorf("未能从画廊页面解析出 token（gid=%s）", gid)
	}
	return token, nil
}

// extractGIDTokenFromHref 从 /g/{gid}/{token}/ 形式的 href 中提取 gid 与 token
//（兼容绝对 URL 与尾部查询参数，如 https://exhentai.org/g/4051934/1649c84977/?p=0）
func extractGIDTokenFromHref(href string) (gid, token string) {
	const prefix = "/g/"
	idx := strings.Index(href, prefix)
	if idx < 0 {
		return "", ""
	}
	rest := href[idx+len(prefix):]
	if q := strings.IndexAny(rest, "?#"); q >= 0 {
		rest = rest[:q]
	}
	parts := strings.SplitN(rest, "/", 2)
	gid = strings.TrimSpace(parts[0])
	if len(parts) > 1 {
		token = strings.TrimSpace(strings.TrimSuffix(parts[1], "/"))
	}
	return gid, token
}

// addedAtRegex 匹配 "newer versions" 列表中链接后的 ", added 2026-07-30 12:13" 发布时间。
var addedAtRegex = regexp.MustCompile(`added\s+(\d{4}-\d{2}-\d{2}\s+\d{2}:\d{2})`)

// parseGalleryRelations 解析详情页中的画廊关系：父画廊 / 更新版列表 / 子画廊。
//
// 说明（基于 _local/MangaExamlpe/Page 真实详情页验证）：
//  1. 父画廊：<a id="parent_0" href="/g/..."> 或 #gdd 元数据表中标签为 "Parent:" 的行。
//  2. 更新版列表：真实页面中 "There are newer versions of this gallery available:" 横幅
//     直接位于 <div id="gnd"> 内部（旧版 E 站页面也可能用 #dms 容器），它罗列**所有**更新版本，
//     且按时间**从旧到新**排列（如 3990907 → [4012290(06-26), 4019697(06-29), 4051934(07-14), 4086937(07-30)]）。
//     因此：Children = 全部更新版（从旧到新）；NewVersionGID = 最新版（最后一个），实现 A→C 一次到位。
//  3. 子画廊：a[id^='child_'] 兜底（与 #gnd 更新版按 gid 去重合并）。
func parseGalleryRelations(doc *goquery.Document) (parentGID, parentToken, newVersionGID, newVersionToken string, children []GalleryRelation) {
	// 1) 父画廊
	doc.Find("a[id^='parent_']").Each(func(_ int, a *goquery.Selection) {
		if parentGID != "" {
			return
		}
		if href, exists := a.Attr("href"); exists {
			parentGID, parentToken = extractGIDTokenFromHref(href)
		}
	})
	// #gdd 中 "Parent:" 行兜底（JHentai 的 parentGalleryUrl 来源）
	if parentGID == "" {
		doc.Find("#gdd tr").Each(func(_ int, tr *goquery.Selection) {
			if parentGID != "" {
				return
			}
			label := strings.TrimSpace(tr.Find("td.gdt1").Text())
			if !strings.HasPrefix(label, "Parent") {
				return
			}
			if href, ok := tr.Find("td.gdt2 a[href*='/g/']").First().Attr("href"); ok {
				parentGID, parentToken = extractGIDTokenFromHref(href)
			}
		})
	}

	// 2) 更新版列表：优先 #gnd（真实页面 "There are newer versions" 容器，从旧到新罗列全部更新版），
	//    兼容 #dms（旧版 E 站容器）与 a[id^='child_']，按 gid 去重。
	children = make([]GalleryRelation, 0)
	childSeen := map[string]bool{}
	appendRelation := func(href, addedAt string) {
		g, t := extractGIDTokenFromHref(href)
		if g == "" || childSeen[g] {
			return
		}
		childSeen[g] = true
		children = append(children, GalleryRelation{GID: g, Token: t, AddedAt: addedAt})
	}
	doc.Find("#gnd").Each(func(_ int, gnd *goquery.Selection) {
		gnd.Find("a[href*='/g/']").Each(func(_ int, a *goquery.Selection) {
			href, _ := a.Attr("href")
			appendRelation(href, extractAddedAt(a))
		})
	})
	doc.Find("#dms a[href*='/g/']").Each(func(_ int, a *goquery.Selection) {
		href, _ := a.Attr("href")
		appendRelation(href, extractAddedAt(a))
	})
	doc.Find("a[id^='child_']").Each(func(_ int, a *goquery.Selection) {
		href, _ := a.Attr("href")
		appendRelation(href, "")
	})

	// 3) 更新目标 = 最新版（A→C 一次到位）：Children 最后一个（#gnd 从旧到新排列）
	if newVersionGID == "" && len(children) > 0 {
		last := children[len(children)-1]
		newVersionGID, newVersionToken = last.GID, last.Token
	}
	return parentGID, parentToken, newVersionGID, newVersionToken, children
}

// extractAddedAt 提取 "newer versions" 列表中链接后文本节点 "added {date}" 的发布时间。
// 真实结构：<a href="...">标题</a>, added 2026-07-30 12:13<br />
func extractAddedAt(a *goquery.Selection) string {
	if a.Length() == 0 || len(a.Nodes) == 0 {
		return ""
	}
	if ns := a.Nodes[0].NextSibling; ns != nil && ns.Type == html.TextNode {
		if m := addedAtRegex.FindStringSubmatch(ns.Data); len(m) > 1 {
			return m[1]
		}
	}
	return ""
}

// GalleryRelationSummary 离线解析详情页 HTML 得到的关系汇总（供调试/测试工具与在线流程复用）
type GalleryRelationSummary struct {
	ParentGID       string            `json:"parentGID"`
	ParentToken     string            `json:"parentToken"`
	NewVersionGID   string            `json:"newVersionGID"`
	NewVersionToken string            `json:"newVersionToken"`
	Children        []GalleryRelation `json:"children"`
}

// ParseGalleryRelationsFromHTML 从本地 HTML 字节流解析画廊关系（无需网络，用于选择器验证与回归测试）
func ParseGalleryRelationsFromHTML(data []byte) (*GalleryRelationSummary, error) {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	parentGID, parentToken, newVersionGID, newVersionToken, children := parseGalleryRelations(doc)
	return &GalleryRelationSummary{
		ParentGID:       parentGID,
		ParentToken:     parentToken,
		NewVersionGID:   newVersionGID,
		NewVersionToken: newVersionToken,
		Children:        children,
	}, nil
}

// extractParentGID 从 /g/{gid}/{token}/ 形式的 href 中提取父画廊 gid（兼容旧调用）
func extractParentGID(href string) string {
	gid, _ := extractGIDTokenFromHref(href)
	return gid
}

// FetchGalleryPreviews 抓取指定页码 (p=0, p=1...) 的预览图切片
func (s *EHService) FetchGalleryPreviews(account *models.AccountSetting, gid, token string, page int,setting *models.EHSetting) ([]PreviewPageDTO, error) {
	client, err := s.BuildClient(account)
	if err != nil {
		return nil, err
	}

	baseURL := GetBaseURL(account, setting)

	// 1. 处理页码对齐：E 站 URL 的 p 参数是 0-based 索引 (p=0 对应第 1 页, p=1 对应第 2 页)
	// 如果前端传入的 page 是从 1 开始的，这里转换为 ehPage = page - 1
	ehPage := page
	if ehPage > 0 {
		ehPage = page - 1
	}

	previewURL := fmt.Sprintf("%s/g/%s/%s/?p=%d", baseURL, gid, token, ehPage)
	req, _ := http.NewRequest("GET", previewURL, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")

	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != 200 {
		return nil, fmt.Errorf("获取第 %d 页预览图失败", page)
	}
	defer resp.Body.Close()

	doc, err := goquery.NewDocumentFromReader(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("解析预览页 HTML 失败")
	}

	previewPages := make([]PreviewPageDTO, 0)

	// 2. 遍历 #gdt 下的元素，统一使用 parsePreviewTile 解析 (兼容 gdtl 大图与 gdtm 雪碧图)
	itemIdx := 1
	doc.Find("#gdt > div, #gdt > a").Each(func(_ int, s *goquery.Selection) {
		if dto, ok := parsePreviewTile(s, itemIdx, baseURL); ok {
			previewPages = append(previewPages, dto)
			itemIdx++
		}
	})

	log.Printf("[EH-PREVIEW-DEBUG] 画廊 [%s] 第 %d 页预览图抓取成功 | 包含切片: %d 张", gid, page, len(previewPages))

	return previewPages, nil
}