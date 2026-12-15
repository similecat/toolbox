package builtins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mineclaw/internal/artifacts"
	"mineclaw/internal/llm"
	"mineclaw/internal/skills"
	"mineclaw/internal/store"
)

// makeMinimalPDF builds a valid multi-page PDF with exact MediaBox dimensions (in points).
func makeMinimalPDF(pages [][2]float64) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, 0, 2+len(pages)*2)
	writeObj := func(id int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", id, body)
	}
	// Object 1: Catalog
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	// Object 2: Pages
	var kids []string
	for i := range pages {
		kids = append(kids, fmt.Sprintf("%d 0 R", 3+i*2))
	}
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages)))
	for i, dims := range pages {
		pageID := 3 + i*2
		contentID := 4 + i*2
		writeObj(pageID, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Contents %d 0 R >>", dims[0], dims[1], contentID))
		stream := fmt.Sprintf("q 0 0 %.2f %.2f re S Q", dims[0], dims[1])
		writeObj(contentID, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	}
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xrefOffset)
	return buf.Bytes()
}

type mockVisionLLM struct{}

func (m *mockVisionLLM) ChatCompletion(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	return &llm.ChatResponse{
		Model: "qwen2.5-vl-7b",
		Choices: []llm.Choice{{
			Message: llm.Message{Role: "assistant", Content: `{"lottery_name":"Powerball","draw_date":"2026-12-20","numbers":[7,14,21,35,42],"powerball":9}`},
		}},
	}, nil
}
func (m *mockVisionLLM) ListModels(_ context.Context) ([]llm.ModelInfo, error) {
	return []llm.ModelInfo{{Name: "qwen2.5-vl-7b", Vision: true}}, nil
}
func (m *mockVisionLLM) Stats() llm.TransportStats { return llm.TransportStats{} }

func TestWebSearchFetchAndSSRF(t *testing.T) {
	dataDir := t.TempDir()
	db, _ := store.Open(filepath.Join(dataDir, "mc.db"))
	defer db.Close()
	mgr, _ := skills.NewManager(db, nil, dataDir)

	ddgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body>
			<a class="result__a" href="https://example.com/news1">Breaking Social News</a>
			<a class="result__snippet">Top story summary here.</a>
		</body></html>`))
	}))
	defer ddgSrv.Close()

	// Test SSRF protection (AllowLoopback=false)
	if err := CheckSSRF("http://127.0.0.1:8080/admin", false); err == nil {
		t.Fatal("expected loopback SSRF to be blocked")
	}
	if err := CheckSSRF("http://169.254.169.254/latest/meta-data", false); err == nil {
		t.Fatal("expected link-local metadata SSRF to be blocked")
	}

	// Register with AllowLoopback=true to test against local httptest server
	if err := RegisterWebSearch(mgr, nil, WebSearchOptions{AllowLoopback: true, DDGBaseURL: ddgSrv.URL}); err != nil {
		t.Fatal(err)
	}
	res, ok, err := mgr.ExecuteTool(context.Background(), 1, "web_search", map[string]any{"query": "social news", "max_results": float64(5)})
	if err != nil || !ok {
		t.Fatalf("web_search failed: %v", err)
	}
	hits := res.(map[string]any)["results"].([]SearchResult)
	if len(hits) != 1 || hits[0].Title != "Breaking Social News" {
		t.Fatalf("unexpected search hits: %+v", hits)
	}

	fRes, _, err := mgr.ExecuteTool(context.Background(), 1, "web_fetch", map[string]any{"url": ddgSrv.URL, "max_chars": float64(50)})
	if err != nil {
		t.Fatalf("web_fetch failed: %v", err)
	}
	if txt := fRes.(map[string]any)["text"].(string); len(txt) == 0 || len(txt) > 50 {
		t.Fatalf("unexpected web_fetch text: %q", txt)
	}
}

func TestVisionAndFilesGuard(t *testing.T) {
	dataDir := t.TempDir()
	db, _ := store.Open(filepath.Join(dataDir, "mc.db"))
	defer db.Close()
	mgr, _ := skills.NewManager(db, nil, dataDir)
	artStore := artifacts.NewStore(db, dataDir, nil)

	_ = RegisterFiles(mgr, dataDir)
	_ = RegisterVision(mgr, artStore, &mockVisionLLM{}, nil)

	// Files write + read + traversal reject
	if _, _, err := mgr.ExecuteTool(context.Background(), 1, "file_write", map[string]any{"path": "notes.txt", "content": "hello"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mgr.ExecuteTool(context.Background(), 1, "file_read", map[string]any{"path": "../other_user/secret.txt"}); err == nil {
		t.Fatal("expected traversal error")
	}

	// Valid PNG image_analyze
	imgPath := filepath.Join(dataDir, "ticket.png")
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	f, _ := os.Create(imgPath)
	_ = png.Encode(f, img)
	_ = f.Close()

	art, err := artStore.RegisterLocal(context.Background(), 1, "ticket.png", "image/png", imgPath, "user")
	if err != nil {
		t.Fatal(err)
	}
	vRes, _, err := mgr.ExecuteTool(context.Background(), 1, "image_analyze", map[string]any{
		"artifact_id": art.ID,
		"prompt":      "Extract lottery numbers",
	})
	if err != nil {
		t.Fatalf("image_analyze failed: %v", err)
	}
	if !strings.Contains(vRes.(map[string]any)["analysis"].(string), "Powerball") {
		t.Fatalf("unexpected vision response: %+v", vRes)
	}

	// Non-image rejected
	badPath := filepath.Join(dataDir, "bad.exe")
	_ = os.WriteFile(badPath, []byte("MZ\x90\x00not-an-image"), 0o644)
	badArt, _ := artStore.RegisterLocal(context.Background(), 1, "bad.exe", "application/octet-stream", badPath, "user")
	if _, _, err := mgr.ExecuteTool(context.Background(), 1, "image_analyze", map[string]any{"artifact_id": badArt.ID, "prompt": "inspect"}); err == nil {
		t.Fatal("expected error for non-image artifact")
	}
}

func TestPDFSplitA3ToA4LandscapePortraitAndCorrupt(t *testing.T) {
	dataDir := t.TempDir()
	db, _ := store.Open(filepath.Join(dataDir, "mc.db"))
	defer db.Close()
	mgr, _ := skills.NewManager(db, nil, dataDir)
	artStore := artifacts.NewStore(db, dataDir, nil)
	_ = RegisterPDFTools(mgr, artStore)

	// 2-page landscape A3 PDF (1190.55 x 841.89 pt) -> 4 A4 pages (~595.28 x 841.89 pt)
	a3Landscape := filepath.Join(dataDir, "poster_a3.pdf")
	_ = os.WriteFile(a3Landscape, makeMinimalPDF([][2]float64{{1190.55, 841.89}, {1190.55, 841.89}}), 0o644)
	art, err := artStore.RegisterLocal(context.Background(), 1, "poster_a3.pdf", "application/pdf", a3Landscape, "user")
	if err != nil {
		t.Fatal(err)
	}

	res, _, err := mgr.ExecuteTool(context.Background(), 1, "pdf_split_a3_to_a4", map[string]any{
		"artifact_id": art.ID,
		"order":       "ltr",
	})
	if err != nil {
		t.Fatalf("pdf_split_a3_to_a4 landscape failed: %v", err)
	}
	m := res.(map[string]any)
	if m["output_pages"].(int) != 4 {
		t.Fatalf("expected 4 output pages, got %v", m["output_pages"])
	}
	dims := m["page_dimensions"].([]PageDimension)
	for _, d := range dims {
		if math.Abs(d.WidthPt-595.28) > 1.0 || math.Abs(d.HeightPt-841.89) > 1.0 {
			t.Fatalf("expected A4 dimensions (~595.28x841.89), got %+v", d)
		}
	}

	// Portrait A3 + rtl order -> 2 landscape A4 halves (~841.89 x 595.28)
	a3Portrait := filepath.Join(dataDir, "portrait_a3.pdf")
	_ = os.WriteFile(a3Portrait, makeMinimalPDF([][2]float64{{841.89, 1190.55}}), 0o644)
	outPortrait := filepath.Join(dataDir, "portrait_a4.pdf")
	cnt, pDims, err := SplitA3ToA4PDF(a3Portrait, outPortrait, "rtl")
	if err != nil || cnt != 2 {
		t.Fatalf("portrait A3 split failed: cnt=%d err=%v", cnt, err)
	}
	if math.Abs(pDims[0].WidthPt-841.89) > 1.0 || math.Abs(pDims[0].HeightPt-595.28) > 1.0 {
		t.Fatalf("unexpected portrait A4 dimensions: %+v", pDims[0])
	}

	// Corrupt / non-PDF rejected
	corruptPath := filepath.Join(dataDir, "fake.pdf")
	_ = os.WriteFile(corruptPath, []byte("not a pdf file"), 0o644)
	if _, _, err := SplitA3ToA4PDF(corruptPath, filepath.Join(dataDir, "x.pdf"), "ltr"); err == nil {
		t.Fatal("expected error for corrupt/non-PDF input")
	}
}

func TestStockAnalysisAndNovelCompiler(t *testing.T) {
	dataDir := t.TempDir()
	db, _ := store.Open(filepath.Join(dataDir, "mc.db"))
	defer db.Close()
	mgr, _ := skills.NewManager(db, nil, dataDir)
	artStore := artifacts.NewStore(db, dataDir, nil)

	// Mock Yahoo Finance chart API for NVDA (bullish uptrend) and INVALID_TICKER_999 (404)
	closes := make([]float64, 60)
	for i := range closes {
		closes[i] = 100.0 + float64(i)*0.8
	}
	yahooSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "INVALID_TICKER_999") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"chart": map[string]any{
				"result": []any{map[string]any{
					"indicators": map[string]any{
						"quote": []any{map[string]any{"close": closes}},
					},
				}},
			},
		})
	}))
	defer yahooSrv.Close()

	_ = RegisterStockAnalysis(mgr, StockOptions{YahooBaseURL: yahooSrv.URL})
	sRes, _, err := mgr.ExecuteTool(context.Background(), 1, "stock_analyze", map[string]any{"symbol": "NVDA", "interval": "1h"})
	if err != nil {
		t.Fatalf("stock_analyze NVDA failed: %v", err)
	}
	sa := sRes.(*StockAnalysisResult)
	if sa.Symbol != "NVDA" || sa.Signal == "" || sa.SMA20 <= 0 {
		t.Fatalf("unexpected stock analysis: %+v", sa)
	}
	if _, _, err := mgr.ExecuteTool(context.Background(), 1, "stock_analyze", map[string]any{"symbol": "INVALID_TICKER_999"}); err == nil {
		t.Fatal("expected error for unknown ticker")
	}

	// Novel writer: compile 10 chapters + missing chapter check
	_ = RegisterNovelWriter(mgr, artStore, dataDir)
	_, _, err = mgr.ExecuteTool(context.Background(), 1, "novel_outline", map[string]any{
		"project": "orbital_lighthouse", "title": "Orbital Lighthouse", "chapters_total": float64(3), "outline": "1,2,3",
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		_, _, err = mgr.ExecuteTool(context.Background(), 1, "novel_write_chapter", map[string]any{
			"project": "orbital_lighthouse", "chapter_number": float64(i), "chapter_title": fmt.Sprintf("Part %d", i), "content": "Story text here.",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Missing chapter 3 must report missing chapter 3
	if _, _, err := mgr.ExecuteTool(context.Background(), 1, "novel_compile_markdown", map[string]any{
		"project": "orbital_lighthouse", "chapters_total": float64(3),
	}); err == nil || !strings.Contains(err.Error(), "missing chapter 3") {
		t.Fatalf("expected missing chapter 3 error, got %v", err)
	}
	// Write chapter 3 and compile
	_, _, _ = mgr.ExecuteTool(context.Background(), 1, "novel_write_chapter", map[string]any{
		"project": "orbital_lighthouse", "chapter_number": float64(3), "chapter_title": "Finale", "content": "The beacon lights up.",
	})
	cRes, _, err := mgr.ExecuteTool(context.Background(), 1, "novel_compile_markdown", map[string]any{
		"project": "orbital_lighthouse", "chapters_total": float64(3),
	})
	if err != nil {
		t.Fatalf("novel_compile_markdown failed: %v", err)
	}
	if cRes.(map[string]any)["artifact_id"].(string) == "" {
		t.Fatalf("expected artifact_id in compiled novel result: %+v", cRes)
	}
}
