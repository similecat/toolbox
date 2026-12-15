package builtins

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"

	"mineclaw/internal/artifacts"
	"mineclaw/internal/skills"
)

// PageDimension describes a single PDF page's dimensions in points.
type PageDimension struct {
	Page        int     `json:"page"`
	WidthPt     float64 `json:"width_pt"`
	HeightPt    float64 `json:"height_pt"`
	Orientation string  `json:"orientation"` // "landscape" or "portrait"
}

// InspectPDFPages returns page count and dimensions for a PDF file.
func InspectPDFPages(pdfPath string) ([]PageDimension, error) {
	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	dims, err := api.PageDimsFile(pdfPath)
	if err != nil {
		return nil, fmt.Errorf("pdf_inspect: cannot read PDF (corrupted, encrypted, or invalid PDF): %w", err)
	}
	out := make([]PageDimension, 0, len(dims))
	for i, d := range dims {
		orient := "portrait"
		if d.Width > d.Height {
			orient = "landscape"
		}
		out = append(out, PageDimension{
			Page:        i + 1,
			WidthPt:     math.Round(d.Width*100) / 100,
			HeightPt:    math.Round(d.Height*100) / 100,
			Orientation: orient,
		})
	}
	return out, nil
}

// SplitA3ToA4PDF splits each page of inPath into two half-pages (Left/Right for landscape, Top/Bottom for portrait)
// and writes the assembled output PDF to outPath. order may be "ltr" (default) or "rtl".
func SplitA3ToA4PDF(inPath, outPath, order string) (int, []PageDimension, error) {
	order = strings.ToLower(strings.TrimSpace(order))
	if order == "" {
		order = "ltr"
	}
	if order != "ltr" && order != "rtl" {
		return 0, nil, fmt.Errorf("invalid order %q (must be 'ltr' or 'rtl')", order)
	}

	// Quick header check + page dims check
	header := make([]byte, 5)
	f, err := os.Open(inPath)
	if err != nil {
		return 0, nil, fmt.Errorf("cannot open input PDF: %w", err)
	}
	_, _ = f.Read(header)
	_ = f.Close()
	if string(header) != "%PDF-" {
		return 0, nil, errors.New("input file is not a valid PDF (missing %PDF- header)")
	}

	dims, err := InspectPDFPages(inPath)
	if err != nil {
		return 0, nil, err
	}
	if len(dims) == 0 {
		return 0, nil, errors.New("input PDF has 0 pages")
	}

	tmpDir, err := os.MkdirTemp("", "mineclaw-pdf-split-*")
	if err != nil {
		return 0, nil, err
	}
	defer os.RemoveAll(tmpDir)

	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed

	var pieceFiles []string
	for i, d := range dims {
		pageNum := i + 1
		singlePath := filepath.Join(tmpDir, fmt.Sprintf("orig_%04d.pdf", pageNum))
		if err := api.TrimFile(inPath, singlePath, []string{fmt.Sprintf("%d", pageNum)}, conf); err != nil {
			return 0, nil, fmt.Errorf("extract page %d failed: %w", pageNum, err)
		}

		// Determine crop boxes for the two halves.
		// PDF coordinate origin is bottom-left.
		var boxA, boxB *model.Box
		if d.WidthPt >= d.HeightPt {
			// Landscape A3 (~1190x842) -> Left A4 [0, 0, w/2, h] and Right A4 [w/2, 0, w, h]
			halfW := d.WidthPt / 2.0
			leftBox := &model.Box{Rect: types.NewRectangle(0, 0, halfW, d.HeightPt)}
			rightBox := &model.Box{Rect: types.NewRectangle(halfW, 0, d.WidthPt, d.HeightPt)}
			if order == "rtl" {
				boxA, boxB = rightBox, leftBox
			} else {
				boxA, boxB = leftBox, rightBox
			}
		} else {
			// Portrait A3 (~842x1190) -> Top A4 [0, h/2, w, h] and Bottom A4 [0, 0, w, h/2]
			halfH := d.HeightPt / 2.0
			topBox := &model.Box{Rect: types.NewRectangle(0, halfH, d.WidthPt, d.HeightPt)}
			bottomBox := &model.Box{Rect: types.NewRectangle(0, 0, d.WidthPt, halfH)}
			if order == "rtl" {
				boxA, boxB = bottomBox, topBox
			} else {
				boxA, boxB = topBox, bottomBox
			}
		}

		part1 := filepath.Join(tmpDir, fmt.Sprintf("p_%04d_1.pdf", pageNum))
		part2 := filepath.Join(tmpDir, fmt.Sprintf("p_%04d_2.pdf", pageNum))
		if err := cropSinglePage(singlePath, part1, boxA, conf); err != nil {
			return 0, nil, fmt.Errorf("crop page %d part 1 failed: %w", pageNum, err)
		}
		if err := cropSinglePage(singlePath, part2, boxB, conf); err != nil {
			return 0, nil, fmt.Errorf("crop page %d part 2 failed: %w", pageNum, err)
		}
		pieceFiles = append(pieceFiles, part1, part2)
	}

	if err := api.MergeCreateFile(pieceFiles, outPath, false, conf); err != nil {
		return 0, nil, fmt.Errorf("merge split pages failed: %w", err)
	}

	if err := api.ValidateFile(outPath, conf); err != nil {
		return 0, nil, fmt.Errorf("output PDF validation failed: %w", err)
	}

	outDims, err := InspectPDFPages(outPath)
	if err != nil {
		return 0, nil, err
	}
	return len(outDims), outDims, nil
}

func cropSinglePage(inPath, outPath string, box *model.Box, _ *model.Configuration) error {
	ctx, err := api.ReadContextFile(inPath)
	if err != nil {
		return err
	}
	if err := pdfcpu.OptimizeXRefTable(ctx); err != nil {
		return err
	}
	pageDict, _, _, err := ctx.PageDict(1, false)
	if err != nil || pageDict == nil {
		return fmt.Errorf("read page 1 dict: %w", err)
	}
	r := box.Rect
	arr := types.Array{
		types.Float(r.LL.X),
		types.Float(r.LL.Y),
		types.Float(r.UR.X),
		types.Float(r.UR.Y),
	}
	pageDict["MediaBox"] = arr
	pageDict["CropBox"] = arr
	return api.WriteContextFile(ctx, outPath)
}

// RegisterPDFTools registers pdf_inspect and pdf_split_a3_to_a4 built-in tools.
func RegisterPDFTools(mgr *skills.Manager, artStore *artifacts.Store) error {
	manifest := skills.Manifest{
		Name:        "pdf-tools",
		Version:     "1.0.0",
		Description: "Inspect PDF page dimensions and split A3 PDF pages into A4 pages.",
		Runtime:     "builtin",
		Permissions: skills.Permissions{Filesystem: "workspace_only", TimeoutSec: 120},
		Tools: []skills.ToolManifest{
			{
				Name:        "pdf_inspect",
				Description: "Inspect a PDF artifact and return its page count and MediaBox dimensions.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"artifact_id": map[string]any{"type": "string"},
					},
					"required": []string{"artifact_id"},
				},
			},
			{
				Name:        "pdf_split_a3_to_a4",
				Description: "Split every A3 page of an uploaded PDF into two A4 pages (Left+Right for landscape, Top+Bottom for portrait) and return a downloadable output artifact.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"artifact_id": map[string]any{"type": "string"},
						"order":       map[string]any{"type": "string", "enum": []string{"ltr", "rtl"}, "default": "ltr"},
					},
					"required": []string{"artifact_id"},
				},
			},
		},
	}

	execs := map[string]skills.BuiltinExecutor{
		"pdf_inspect": func(ctx context.Context, userID int64, args map[string]any) (any, error) {
			artID, _ := args["artifact_id"].(string)
			art, err := artStore.Get(ctx, userID, artID)
			if err != nil {
				return nil, err
			}
			dims, err := InspectPDFPages(art.LocalPath)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"artifact_id": artID,
				"filename":    art.Filename,
				"page_count":  len(dims),
				"pages":       dims,
			}, nil
		},
		"pdf_split_a3_to_a4": func(ctx context.Context, userID int64, args map[string]any) (any, error) {
			artID, _ := args["artifact_id"].(string)
			order, _ := args["order"].(string)
			art, err := artStore.Get(ctx, userID, artID)
			if err != nil {
				return nil, err
			}
			outName := strings.TrimSuffix(art.Filename, filepath.Ext(art.Filename)) + "_a4.pdf"
			tmpOut := filepath.Join(os.TempDir(), "mc_"+artID+"_a4.pdf")
			defer os.Remove(tmpOut)

			pageCount, outDims, err := SplitA3ToA4PDF(art.LocalPath, tmpOut, order)
			if err != nil {
				return nil, err
			}
			outArt, err := artStore.RegisterLocal(ctx, userID, outName, "application/pdf", tmpOut, "mineclaw")
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"ok":               true,
				"source_artifact":  artID,
				"artifact_id":      outArt.ID,
				"filename":         outArt.Filename,
				"download_url":     outArt.DownloadURL,
				"output_pages":     pageCount,
				"page_dimensions":  outDims,
			}, nil
		},
	}
	return mgr.RegisterBuiltin(manifest, execs)
}
