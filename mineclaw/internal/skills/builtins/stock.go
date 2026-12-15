package builtins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"mineclaw/internal/skills"
)

var tickerRe = regexp.MustCompile(`^[A-Z0-9.\-^]{1,16}$`)

// StockOptions allows tests to point Yahoo Finance requests to a mock HTTP server.
type StockOptions struct {
	HTTPClient    *http.Client
	YahooBaseURL  string
}

// StockAnalysisResult holds deterministic technical analysis metrics and signal.
type StockAnalysisResult struct {
	Symbol        string  `json:"symbol"`
	Interval      string  `json:"interval"`
	Price         float64 `json:"price"`
	PreviousClose float64 `json:"previous_close"`
	ChangePct     float64 `json:"change_pct"`
	SMA20         float64 `json:"sma20"`
	SMA50         float64 `json:"sma50"`
	RSI14         float64 `json:"rsi14"`
	MACD          float64 `json:"macd"`
	MACDSignal    float64 `json:"macd_signal"`
	MACDHist      float64 `json:"macd_hist"`
	Signal        string  `json:"signal"` // BUY, HOLD, SELL
	Rationale     string  `json:"rationale"`
	Candles       int     `json:"candles"`
}

// ComputeStockAnalysis calculates SMA20, SMA50, RSI(14), MACD(12,26,9) and deterministic BUY/HOLD/SELL signal.
func ComputeStockAnalysis(symbol, interval string, closes []float64) (*StockAnalysisResult, error) {
	if len(closes) < 20 {
		return nil, fmt.Errorf("insufficient OHLCV data for %s (need >= 20 closes, got %d)", symbol, len(closes))
	}
	price := closes[len(closes)-1]
	prev := closes[len(closes)-2]
	changePct := 0.0
	if prev != 0 {
		changePct = ((price - prev) / prev) * 100.0
	}

	sma20 := calcSMA(closes, 20)
	sma50 := calcSMA(closes, minInt(50, len(closes)))
	rsi14 := calcRSI(closes, 14)
	macd, macdSig, macdHist := calcMACD(closes)

	score := 0
	var reasons []string
	if price > sma20 && sma20 >= sma50 {
		score += 2
		reasons = append(reasons, "price above SMA20 & SMA50 (bullish trend)")
	} else if price < sma20 && sma20 <= sma50 {
		score -= 2
		reasons = append(reasons, "price below SMA20 & SMA50 (bearish trend)")
	}
	if rsi14 < 35 {
		score += 2
		reasons = append(reasons, fmt.Sprintf("RSI(14)=%.1f oversold", rsi14))
	} else if rsi14 > 70 {
		score -= 2
		reasons = append(reasons, fmt.Sprintf("RSI(14)=%.1f overbought", rsi14))
	}
	if macdHist > 0 {
		score++
		reasons = append(reasons, "positive MACD histogram")
	} else if macdHist < 0 {
		score--
		reasons = append(reasons, "negative MACD histogram")
	}

	signal := "HOLD"
	if score >= 2 {
		signal = "BUY"
	} else if score <= -2 {
		signal = "SELL"
	}
	if len(reasons) == 0 {
		reasons = append(reasons, "mixed neutral indicators")
	}

	return &StockAnalysisResult{
		Symbol:        symbol,
		Interval:      interval,
		Price:         round2(price),
		PreviousClose: round2(prev),
		ChangePct:     round2(changePct),
		SMA20:         round2(sma20),
		SMA50:         round2(sma50),
		RSI14:         round2(rsi14),
		MACD:          round4(macd),
		MACDSignal:    round4(macdSig),
		MACDHist:      round4(macdHist),
		Signal:        signal,
		Rationale:     strings.Join(reasons, "; "),
		Candles:       len(closes),
	}, nil
}

// RegisterStockAnalysis registers the stock_analyze built-in tool.
func RegisterStockAnalysis(mgr *skills.Manager, opts StockOptions) error {
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	if opts.YahooBaseURL == "" {
		opts.YahooBaseURL = "https://query1.finance.yahoo.com"
	}

	manifest := skills.Manifest{
		Name:        "stock-analysis",
		Version:     "1.0.0",
		Description: "Fetch live stock quotes & OHLCV candles, compute SMA/RSI/MACD indicators, and produce a BUY/HOLD/SELL signal.",
		Runtime:     "builtin",
		Permissions: skills.Permissions{Network: true, Filesystem: "none", TimeoutSec: 30},
		Tools: []skills.ToolManifest{
			{
				Name:        "stock_analyze",
				Description: "Analyze a stock ticker symbol (e.g. NVDA, AAPL) and return price, SMA20, SMA50, RSI14, MACD, and BUY/HOLD/SELL signal.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"symbol":   map[string]any{"type": "string", "description": "Stock ticker symbol, e.g. NVDA"},
						"interval": map[string]any{"type": "string", "enum": []string{"1h", "1d"}, "default": "1h"},
					},
					"required": []string{"symbol"},
				},
			},
		},
	}

	execs := map[string]skills.BuiltinExecutor{
		"stock_analyze": func(ctx context.Context, _ int64, args map[string]any) (any, error) {
			symbol, _ := args["symbol"].(string)
			symbol = strings.ToUpper(strings.TrimSpace(symbol))
			if !tickerRe.MatchString(symbol) {
				return nil, fmt.Errorf("invalid stock ticker symbol %q", symbol)
			}
			interval, _ := args["interval"].(string)
			if interval == "" {
				interval = "1h"
			}
			rng := "1mo"
			if interval == "1d" {
				rng = "6mo"
			}

			u := fmt.Sprintf("%s/v8/finance/chart/%s?interval=%s&range=%s",
				strings.TrimRight(opts.YahooBaseURL, "/"),
				url.PathEscape(symbol),
				url.QueryEscape(interval),
				url.QueryEscape(rng))
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; MineclawStock/1.0)")
			resp, err := opts.HTTPClient.Do(req)
			if err != nil {
				return nil, fmt.Errorf("stock_analyze upstream error (retryable): %w", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
				return nil, fmt.Errorf("stock_analyze upstream HTTP %d (retryable)", resp.StatusCode)
			}
			if resp.StatusCode == http.StatusNotFound {
				return nil, fmt.Errorf("stock_analyze: unknown ticker %q (HTTP 404)", symbol)
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
				return nil, fmt.Errorf("stock_analyze HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
			}

			var parsed struct {
				Chart struct {
					Result []struct {
						Indicators struct {
							Quote []struct {
								Close []*float64 `json:"close"`
							} `json:"quote"`
						} `json:"indicators"`
					} `json:"result"`
					Error any `json:"error"`
				} `json:"chart"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
				return nil, fmt.Errorf("stock_analyze decode failed: %w", err)
			}
			if len(parsed.Chart.Result) == 0 || len(parsed.Chart.Result[0].Indicators.Quote) == 0 {
				return nil, errors.New("stock_analyze: unknown ticker or no chart data returned")
			}
			rawCloses := parsed.Chart.Result[0].Indicators.Quote[0].Close
			closes := make([]float64, 0, len(rawCloses))
			for _, c := range rawCloses {
				if c != nil && !math.IsNaN(*c) && *c > 0 {
					closes = append(closes, *c)
				}
			}
			return ComputeStockAnalysis(symbol, interval, closes)
		},
	}
	return mgr.RegisterBuiltin(manifest, execs)
}

func calcSMA(vals []float64, period int) float64 {
	if len(vals) < period || period <= 0 {
		return 0
	}
	sum := 0.0
	for _, v := range vals[len(vals)-period:] {
		sum += v
	}
	return sum / float64(period)
}

func calcEMA(vals []float64, period int) []float64 {
	out := make([]float64, len(vals))
	if len(vals) == 0 {
		return out
	}
	k := 2.0 / float64(period+1)
	out[0] = vals[0]
	for i := 1; i < len(vals); i++ {
		out[i] = vals[i]*k + out[i-1]*(1-k)
	}
	return out
}

func calcRSI(vals []float64, period int) float64 {
	if len(vals) <= period {
		return 50
	}
	gains, losses := 0.0, 0.0
	for i := 1; i <= period; i++ {
		d := vals[i] - vals[i-1]
		if d > 0 {
			gains += d
		} else {
			losses -= d
		}
	}
	avgGain := gains / float64(period)
	avgLoss := losses / float64(period)
	for i := period + 1; i < len(vals); i++ {
		d := vals[i] - vals[i-1]
		g, l := 0.0, 0.0
		if d > 0 {
			g = d
		} else {
			l = -d
		}
		avgGain = (avgGain*float64(period-1) + g) / float64(period)
		avgLoss = (avgLoss*float64(period-1) + l) / float64(period)
	}
	if avgLoss == 0 {
		return 100
	}
	rs := avgGain / avgLoss
	return 100 - (100 / (1 + rs))
}

func calcMACD(vals []float64) (macd, signal, hist float64) {
	ema12 := calcEMA(vals, 12)
	ema26 := calcEMA(vals, 26)
	macdLine := make([]float64, len(vals))
	for i := range vals {
		macdLine[i] = ema12[i] - ema26[i]
	}
	sigLine := calcEMA(macdLine, 9)
	last := len(vals) - 1
	return macdLine[last], sigLine[last], macdLine[last] - sigLine[last]
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
