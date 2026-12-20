package services

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseGalleryDetailResponse_HTTP200BlocksAndInvalid(t *testing.T) {
	t.Run("HTTP 200 IP ban", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/html; charset=UTF-8"}},
			Body:       io.NopCloser(strings.NewReader("Your IP address has been temporarily banned for excessive pageloads.")),
		}
		_, err := parseGalleryDetailResponse(resp, "123", "abc", "https://exhentai.org")
		var rateErr *ErrRateLimited
		if !errors.As(err, &rateErr) {
			t.Fatalf("期望返回 ErrRateLimited，实际: %v", err)
		}
	})

	t.Run("HTTP 200 Sad Panda image", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"image/gif"}},
			Body:       io.NopCloser(strings.NewReader("GIF89a...")),
		}
		_, err := parseGalleryDetailResponse(resp, "123", "abc", "https://exhentai.org")
		var sessErr *ErrEHSession
		if !errors.As(err, &sessErr) {
			t.Fatalf("期望返回 ErrEHSession，实际: %v", err)
		}
	})

	t.Run("HTTP 200 empty HTML without title", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/html"}},
			Body:       io.NopCloser(strings.NewReader("<html><body><div>something went wrong</div></body></html>")),
		}
		_, err := parseGalleryDetailResponse(resp, "123", "abc", "https://exhentai.org")
		if err == nil {
			t.Fatal("空标题页面应返回错误而非空画廊")
		}
	})
}

func TestFetchGalleryGDataBatchWithClient(t *testing.T) {
	t.Run("parses batch metadata", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Content-Type") != "text/plain" {
				t.Fatalf("Content-Type 应为 text/plain，实际: %s", r.Header.Get("Content-Type"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"gmetadata": [
					{
						"gid": 1001,
						"token": "tok1",
						"title": "Gallery 1",
						"posted": "1700000000",
						"rating": "4.65",
						"expunged": false,
						"tags": ["language:chinese", "female:sole female"]
					},
					{
						"gid": 1002,
						"token": "tok2",
						"error": "Key missing, or incorrect key provided."
					}
				]
			}`))
		}))
		defer srv.Close()

		svc := &EHService{}
		items, err := svc.fetchGalleryGDataBatchWithClient(srv.Client(), srv.URL, []GDataGalleryRef{
			{GID: "1001", Token: "tok1"},
			{GID: "1002", Token: "tok2"},
		})
		if err != nil {
			t.Fatalf("期望成功，实际错误: %v", err)
		}
		if len(items) != 2 {
			t.Fatalf("期望 2 条元数据，实际 %d", len(items))
		}
		if items[0].GID != 1001 || items[0].Rating != "4.65" || items[0].Posted != "1700000000" || len(items[0].Tags) != 2 {
			t.Fatalf("第一条元数据解析不符: %+v", items[0])
		}
		if items[1].Error == "" {
			t.Fatalf("第二条应包含 error 字段: %+v", items[1])
		}
	})

	t.Run("blocks HTTP 200 IP ban text", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Your IP address has been temporarily banned"))
		}))
		defer srv.Close()

		svc := &EHService{}
		_, err := svc.fetchGalleryGDataBatchWithClient(srv.Client(), srv.URL, []GDataGalleryRef{
			{GID: "1001", Token: "tok1"},
		})
		var rateErr *ErrRateLimited
		if !errors.As(err, &rateErr) {
			t.Fatalf("期望 ErrRateLimited，实际: %v", err)
		}
	})

	t.Run("blocks non-JSON error payload", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"error":"IP temporarily banned"}`))
		}))
		defer srv.Close()

		svc := &EHService{}
		_, err := svc.fetchGalleryGDataBatchWithClient(srv.Client(), srv.URL, []GDataGalleryRef{
			{GID: "1001", Token: "tok1"},
		})
		if err == nil {
			t.Fatal("带 error 字段的 gdata 响应应返回错误")
		}
	})
}
