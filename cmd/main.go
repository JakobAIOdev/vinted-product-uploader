package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	mathrand "math/rand"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
	"github.com/joho/godotenv"
)

const (
	defaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	defaultSecChUA   = `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`
)

type Config struct {
	Domain       string
	AccessToken  string
	RefreshToken string
	GAClientID   string
	CapSolverKey string
	ProxyFile    string
	CSVFile      string
	ResultsFile  string
	Delay        time.Duration
	Jitter       time.Duration
	MaxItems     int
	DryRun       bool
}

type ItemInput struct {
	Title                 string   `json:"title"`
	Description           string   `json:"description"`
	BrandID               int64    `json:"brand_id"`
	Brand                 string   `json:"brand"`
	SizeID                int64    `json:"size_id"`
	CatalogID             int64    `json:"catalog_id"`
	Price                 float64  `json:"price"`
	Currency              string   `json:"currency"`
	PackageSizeID         int64    `json:"package_size_id"`
	ColorIDs              []int64  `json:"color_ids"`
	ConditionIDs          []int64  `json:"condition_ids"`
	PhotoRefs             []string `json:"photo_refs"`
	MeasurementLength     *float64 `json:"measurement_length,omitempty"`
	MeasurementWidth      *float64 `json:"measurement_width,omitempty"`
	IsUnisex              bool     `json:"is_unisex"`
	ISBN                  *string  `json:"isbn,omitempty"`
	Manufacturer          *string  `json:"manufacturer,omitempty"`
	ManufacturerLabelling *string  `json:"manufacturer_labelling,omitempty"`
}

type AssignedPhoto struct {
	ID          int64 `json:"id"`
	Orientation int   `json:"orientation"`
}

type UploadedItem struct {
	ID  int64  `json:"id"`
	URL string `json:"url"`
}

type Uploader struct {
	cfg        Config
	proxies    []string
	proxyIndex int
	proxy      string
	client     tls_client.HttpClient
	csrfToken  string
	anonID     string
	datadome   string
}

func main() {
	if err := godotenv.Load(); err != nil && !os.IsNotExist(err) {
		log.Printf("[env] %v", err)
	}

	cfg := loadConfig()
	items, err := loadItems(cfg.CSVFile)
	if err != nil {
		log.Fatal(err)
	}
	if cfg.MaxItems > 0 && cfg.MaxItems < len(items) {
		items = items[:cfg.MaxItems]
	}
	if err := validateConfig(cfg, items); err != nil {
		log.Fatal(err)
	}

	if cfg.DryRun {
		log.Printf("[dry-run] loaded %d item(s) from %s", len(items), cfg.CSVFile)
		for i, item := range items {
			log.Printf("[dry-run] #%d title=%q photos=%d price=%.2f %s", i+1, item.Title, len(item.PhotoRefs), item.Price, item.currency())
		}
		return
	}

	ctx := context.Background()
	uploader, err := NewUploader(cfg)
	if err != nil {
		log.Fatal(err)
	}

	for idx, item := range items {
		log.Printf("[batch] item %d/%d: %s", idx+1, len(items), item.Title)
		result, err := uploader.UploadItem(ctx, item)
		if err != nil {
			log.Printf("[batch] failed item %d/%d: %v", idx+1, len(items), err)
			if writeErr := appendResult(cfg.ResultsFile, item, nil, err); writeErr != nil {
				log.Printf("[output] write result failed: %v", writeErr)
			}
		} else {
			log.Printf("[batch] uploaded item %d/%d id=%d url=%s", idx+1, len(items), result.ID, result.URL)
			if writeErr := appendResult(cfg.ResultsFile, item, result, nil); writeErr != nil {
				log.Printf("[output] write result failed: %v", writeErr)
			}
		}

		if idx < len(items)-1 {
			wait := delayWithJitter(cfg.Delay, cfg.Jitter)
			log.Printf("[delay] waiting %s before next item", wait.Round(time.Second))
			time.Sleep(wait)
		}
	}
}

func loadConfig() Config {
	delay := durationEnv("DELAY", 45*time.Second)
	jitter := durationEnv("DELAY_JITTER", 15*time.Second)

	var cfg Config
	flag.StringVar(&cfg.Domain, "domain", env("DOMAIN", "vinted.de"), "Vinted domain, for example vinted.de")
	flag.StringVar(&cfg.AccessToken, "access-token", env("ACCESS_TOKEN", ""), "access_token_web cookie")
	flag.StringVar(&cfg.RefreshToken, "refresh-token", env("REFRESH_TOKEN", ""), "refresh_token_web cookie")
	flag.StringVar(&cfg.GAClientID, "ga-client-id", env("GA_CLIENT_ID", ""), "GA client id")
	flag.StringVar(&cfg.CapSolverKey, "capsolver-key", env("CAPSOLVER_KEY", ""), "CapSolver API key for DataDome challenges")
	flag.StringVar(&cfg.ProxyFile, "proxies", env("PROXY_FILE", "proxies.txt"), "proxy file")
	flag.StringVar(&cfg.CSVFile, "csv", env("CSV_FILE", "products.csv"), "products CSV file")
	flag.StringVar(&cfg.ResultsFile, "results", env("RESULTS_FILE", "output/upload_results.csv"), "upload results CSV file")
	flag.DurationVar(&cfg.Delay, "delay", delay, "base delay between uploads")
	flag.DurationVar(&cfg.Jitter, "jitter", jitter, "random extra delay range")
	flag.IntVar(&cfg.MaxItems, "max", intEnv("MAX_ITEMS", 0), "maximum items to upload; 0 means all")
	flag.BoolVar(&cfg.DryRun, "dry-run", false, "validate config without calling Vinted")
	flag.Parse()

	cfg.Domain = normalizeDomain(cfg.Domain)
	return cfg
}

func validateConfig(cfg Config, items []ItemInput) error {
	if cfg.Domain == "" {
		return errors.New("DOMAIN is required")
	}
	if len(items) == 0 {
		return errors.New("items file contains no items")
	}
	for i, item := range items {
		if err := item.validate(); err != nil {
			return fmt.Errorf("item %d: %w", i+1, err)
		}
	}
	if strings.TrimSpace(cfg.AccessToken) == "" && !cfg.DryRun {
		return errors.New("ACCESS_TOKEN is required")
	}
	return nil
}

func NewUploader(cfg Config) (*Uploader, error) {
	proxies, err := loadProxies(cfg.ProxyFile)
	if err != nil {
		log.Printf("[proxy] %v", err)
	}

	u := &Uploader{cfg: cfg, proxies: proxies}
	if len(proxies) > 0 {
		u.proxy = proxies[mathrand.Intn(len(proxies))]
		log.Printf("[proxy] loaded %d proxies; using %s", len(proxies), maskProxy(u.proxy))
	} else {
		log.Printf("[proxy] no proxies loaded; using direct connection")
	}

	if err := u.resetClient(); err != nil {
		return nil, err
	}
	return u, nil
}

func (u *Uploader) UploadItem(ctx context.Context, item ItemInput) (*UploadedItem, error) {
	if err := u.WarmUp(ctx); err != nil {
		return nil, err
	}
	if err := u.ProbeDataDome(ctx); err != nil {
		return nil, err
	}

	uploadSessionID, err := u.CreateUploadSession(ctx)
	if err != nil {
		return nil, err
	}
	log.Printf("[session] upload_session_id=%s", uploadSessionID)

	photos := make([]AssignedPhoto, 0, len(item.PhotoRefs))
	for idx, photoRef := range item.PhotoRefs {
		photoID, err := u.UploadPhoto(ctx, photoRef)
		if err != nil {
			return nil, fmt.Errorf("upload photo %d: %w", idx+1, err)
		}
		photos = append(photos, AssignedPhoto{ID: photoID, Orientation: 0})
		log.Printf("[photo] uploaded %d/%d id=%d", idx+1, len(item.PhotoRefs), photoID)
	}

	return u.PostItem(ctx, item, uploadSessionID, photos)
}

func (u *Uploader) WarmUp(ctx context.Context) error {
	u.injectAuthCookies()

	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, u.baseURL()+"/", nil)
	if err != nil {
		return err
	}
	req.Header = fhttp.Header{
		"User-Agent": {defaultUserAgent},
		"Accept":     {"text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8"},
	}

	resp, err := u.client.Do(req)
	if err != nil {
		return fmt.Errorf("warmup: %w", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("warmup failed HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}

	u.csrfToken = extractCSRF(body)
	u.anonID = u.cookieValue("anon_id")
	log.Printf("[warmup] csrf=%v anon_id=%v", u.csrfToken != "", u.anonID != "")
	return nil
}

func (u *Uploader) ProbeDataDome(ctx context.Context) error {
	body := bytes.NewBufferString("{}")
	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodPost, u.baseURL()+"/api/v2/item_upload/items", body)
	if err != nil {
		return err
	}
	req.Header = u.apiHeaders()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Referer", u.baseURL()+"/items/new")

	resp, err := u.client.Do(req)
	if err != nil {
		return fmt.Errorf("datadome probe: %w", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	log.Printf("[dd] probe status=%d", resp.StatusCode)
	if !isDataDomeChallenge(respBody) {
		return nil
	}
	return u.solveAndApplyDataDome(ctx, respBody)
}

func (u *Uploader) CreateUploadSession(ctx context.Context) (string, error) {
	u.injectAuthCookies()
	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, u.baseURL()+"/items/new", nil)
	if err != nil {
		return "", err
	}
	req.Header = u.browserHeaders()
	req.Header.Set("Referer", u.baseURL()+"/")
	req.Header.Set("Upgrade-Insecure-Requests", "1")

	resp, err := u.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("create upload session: %w", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("create upload session HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}

	sessionID := extractUploadSessionID(body)
	if sessionID == "" {
		return "", fmt.Errorf("uploadSessionId not found: %s", truncate(string(body), 400))
	}
	return sessionID, nil
}

func (u *Uploader) UploadPhoto(ctx context.Context, photoURL string) (int64, error) {
	photoBytes, filename, contentType, err := downloadPhoto(ctx, photoURL)
	if err != nil {
		return 0, err
	}

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if err := writer.WriteField("photo[type]", "item"); err != nil {
		return 0, err
	}
	if err := writer.WriteField("photo[temp_uuid]", newUUID()); err != nil {
		return 0, err
	}

	partHeader := textproto.MIMEHeader{}
	partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="photo[file]"; filename="%s"`, escapeQuotes(filename)))
	partHeader.Set("Content-Type", contentType)
	part, err := writer.CreatePart(partHeader)
	if err != nil {
		return 0, err
	}
	if _, err := part.Write(photoBytes); err != nil {
		return 0, err
	}
	if err := writer.Close(); err != nil {
		return 0, err
	}

	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodPost, u.baseURL()+"/api/v2/photos", &buf)
	if err != nil {
		return 0, err
	}
	req.Header = u.apiHeaders()
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Referer", u.baseURL()+"/items/new")

	resp, err := u.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("photo upload: %w", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if isDataDomeChallenge(body) {
		if err := u.solveAndApplyDataDome(ctx, body); err != nil {
			return 0, err
		}
		return u.UploadPhoto(ctx, photoURL)
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return 0, fmt.Errorf("photo upload HTTP %d: %s", resp.StatusCode, truncate(string(body), 400))
	}

	var out struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, fmt.Errorf("decode photo response: %w", err)
	}
	if out.ID == 0 {
		return 0, fmt.Errorf("photo response did not include id: %s", truncate(string(body), 300))
	}
	return out.ID, nil
}

func (u *Uploader) PostItem(ctx context.Context, item ItemInput, uploadSessionID string, photos []AssignedPhoto) (*UploadedItem, error) {
	payload := map[string]any{
		"item":              item.toVintedPayload(photos),
		"feedback_id":       nil,
		"push_up":           false,
		"parcel":            nil,
		"upload_session_id": uploadSessionID,
		"ga_client_id":      u.cfg.GAClientID,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	respBody, status, err := u.postItemPayload(ctx, bodyBytes)
	if err != nil {
		return nil, err
	}
	if isDataDomeChallenge(respBody) {
		if err := u.solveAndApplyDataDome(ctx, respBody); err != nil {
			return nil, err
		}
		time.Sleep(3 * time.Second)
		respBody, status, err = u.postItemPayload(ctx, bodyBytes)
		if err != nil {
			return nil, err
		}
	}
	if status != 200 && status != 201 {
		return nil, fmt.Errorf("item upload HTTP %d: %s", status, truncate(string(respBody), 700))
	}

	var parsed struct {
		Item UploadedItem `json:"item"`
		ID   int64        `json:"id"`
		URL  string       `json:"url"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("decode item response: %w", err)
	}
	if parsed.Item.ID == 0 {
		parsed.Item.ID = parsed.ID
	}
	if parsed.Item.URL == "" {
		parsed.Item.URL = parsed.URL
	}
	return &parsed.Item, nil
}

func (u *Uploader) postItemPayload(ctx context.Context, body []byte) ([]byte, int, error) {
	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodPost, u.baseURL()+"/api/v2/item_upload/items", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header = u.apiHeaders()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Referer", u.baseURL()+"/items/new")
	req.Header.Set("X-Enable-Dynamic-Attribute-Condition", "true")
	req.Header.Set("X-Enable-Dynamic-Attribute-Video-Game-Rating", "true")
	req.Header.Set("X-Upload-Form", "true")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")

	resp, err := u.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("post item: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	log.Printf("[upload] status=%d body=%s", resp.StatusCode, truncate(string(respBody), 250))
	return respBody, resp.StatusCode, nil
}

func (u *Uploader) solveAndApplyDataDome(ctx context.Context, body []byte) error {
	challengeURL := extractChallengeURL(body)
	if challengeURL == "" {
		return fmt.Errorf("datadome challenge detected, but captcha url was not found: %s", truncate(string(body), 300))
	}
	if strings.Contains(challengeURL, "t=bv") {
		if u.rotateProxy() {
			return u.WarmUp(ctx)
		}
		return errors.New("datadome says proxy/browser is blocked and no alternate proxy is available")
	}
	if strings.TrimSpace(u.cfg.CapSolverKey) == "" {
		return fmt.Errorf("datadome challenge requires CAPSOLVER_KEY: %s", challengeURL)
	}

	log.Printf("[dd] solving challenge via CapSolver")
	cookie, err := solveDataDome(ctx, u.cfg.CapSolverKey, u.baseURL()+"/", challengeURL, u.proxy, defaultUserAgent)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "proxy") && u.rotateProxy() {
			return u.WarmUp(ctx)
		}
		return err
	}
	u.datadome = cookie
	u.setCookie("datadome", cookie)
	log.Printf("[dd] cookie applied: %s...", truncate(cookie, 20))
	return nil
}

func (u *Uploader) rotateProxy() bool {
	if len(u.proxies) < 2 {
		return false
	}
	current := u.proxy
	for i := 0; i < len(u.proxies); i++ {
		u.proxyIndex = (u.proxyIndex + 1) % len(u.proxies)
		if u.proxies[u.proxyIndex] != current {
			u.proxy = u.proxies[u.proxyIndex]
			u.datadome = ""
			if err := u.resetClient(); err != nil {
				log.Printf("[proxy] reset client after rotation failed: %v", err)
				return false
			}
			log.Printf("[proxy] switched to %s", maskProxy(u.proxy))
			return true
		}
	}
	return false
}

func (u *Uploader) resetClient() error {
	jar := tls_client.NewCookieJar()
	options := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(30),
		tls_client.WithClientProfile(profiles.Chrome_131),
		tls_client.WithCookieJar(jar),
	}
	if u.proxy != "" {
		options = append(options, tls_client.WithProxyUrl(u.proxy))
	}

	client, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), options...)
	if err != nil {
		return fmt.Errorf("create tls client: %w", err)
	}
	u.client = client
	u.csrfToken = ""
	u.anonID = ""
	u.injectAuthCookies()
	return nil
}

func (u *Uploader) apiHeaders() fhttp.Header {
	h := u.browserHeaders()
	h.Set("Accept", "application/json, text/plain, */*")
	h.Set("Locale", locale(u.cfg.Domain))
	h.Set("Origin", u.baseURL())
	h.Set("Referer", u.baseURL()+"/items/new")
	h.Set("Sec-Fetch-Dest", "empty")
	h.Set("Sec-Fetch-Mode", "cors")
	h.Set("Sec-Fetch-Site", "same-origin")
	h.Set("Cookie", u.cookieHeader())
	if u.csrfToken != "" {
		h.Set("X-Csrf-Token", u.csrfToken)
	}
	if u.anonID != "" {
		h.Set("X-Anon-Id", u.anonID)
	}
	return h
}

func (u *Uploader) browserHeaders() fhttp.Header {
	return fhttp.Header{
		"User-Agent":         {defaultUserAgent},
		"Accept":             {"text/html,application/xhtml+xml,*/*;q=0.8"},
		"Accept-Language":    {acceptLanguage(u.cfg.Domain)},
		"Sec-Ch-Ua":          {defaultSecChUA},
		"Sec-Ch-Ua-Mobile":   {"?0"},
		"Sec-Ch-Ua-Platform": {`"Windows"`},
		"Cookie":             {u.cookieHeader()},
	}
}

func (u *Uploader) cookieHeader() string {
	parts := []string{"access_token_web=" + u.cfg.AccessToken}
	if u.cfg.RefreshToken != "" {
		parts = append(parts, "refresh_token_web="+u.cfg.RefreshToken)
	}
	if u.datadome != "" {
		parts = append([]string{"datadome=" + u.datadome}, parts...)
	}
	return strings.Join(parts, "; ")
}

func (u *Uploader) injectAuthCookies() {
	u.setCookie("access_token_web", u.cfg.AccessToken)
	if u.cfg.RefreshToken != "" {
		u.setCookie("refresh_token_web", u.cfg.RefreshToken)
	}
	if u.datadome != "" {
		u.setCookie("datadome", u.datadome)
	}
}

func (u *Uploader) setCookie(name, value string) {
	if value == "" || u.client == nil {
		return
	}
	parsed, _ := url.Parse(u.baseURL() + "/")
	u.client.SetCookies(parsed, []*fhttp.Cookie{{Name: name, Value: value, Path: "/"}})
}

func (u *Uploader) cookieValue(name string) string {
	parsed, _ := url.Parse(u.baseURL() + "/")
	for _, cookie := range u.client.GetCookies(parsed) {
		if cookie.Name == name {
			return cookie.Value
		}
	}
	return ""
}

func (u *Uploader) baseURL() string {
	return "https://www." + u.cfg.Domain
}

func (item ItemInput) validate() error {
	if strings.TrimSpace(item.Title) == "" {
		return errors.New("title is required")
	}
	if strings.TrimSpace(item.Description) == "" {
		return errors.New("description is required")
	}
	if item.BrandID == 0 {
		return errors.New("brand_id is required")
	}
	if item.SizeID == 0 {
		return errors.New("size_id is required")
	}
	if item.CatalogID == 0 {
		return errors.New("catalog_id is required")
	}
	if item.Price <= 0 {
		return errors.New("price must be greater than zero")
	}
	if item.PackageSizeID == 0 {
		return errors.New("package_size_id is required")
	}
	if len(item.ConditionIDs) == 0 {
		return errors.New("condition_ids is required")
	}
	if len(item.PhotoRefs) == 0 {
		return errors.New("image_dir or photo_urls is required")
	}
	return nil
}

func (item ItemInput) currency() string {
	if strings.TrimSpace(item.Currency) == "" {
		return "EUR"
	}
	return strings.ToUpper(strings.TrimSpace(item.Currency))
}

func (item ItemInput) toVintedPayload(photos []AssignedPhoto) map[string]any {
	return map[string]any{
		"id":                     nil,
		"currency":               item.currency(),
		"temp_uuid":              newUUID(),
		"title":                  item.Title,
		"description":            item.Description,
		"brand_id":               item.BrandID,
		"brand":                  item.Brand,
		"size_id":                item.SizeID,
		"catalog_id":             item.CatalogID,
		"isbn":                   item.ISBN,
		"is_unisex":              item.IsUnisex,
		"price":                  trimFloat(item.Price),
		"package_size_id":        item.PackageSizeID,
		"shipment_prices":        map[string]any{"domestic": nil, "international": nil},
		"color_ids":              item.ColorIDs,
		"assigned_photos":        photos,
		"measurement_length":     item.MeasurementLength,
		"measurement_width":      item.MeasurementWidth,
		"item_attributes":        []map[string]any{{"code": "condition", "ids": item.ConditionIDs}},
		"manufacturer":           item.Manufacturer,
		"manufacturer_labelling": item.ManufacturerLabelling,
	}
}

func loadItems(path string) ([]ItemInput, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open products CSV %s: %w", path, err)
	}
	defer file.Close()

	reader := csv.NewReader(file)
	reader.TrimLeadingSpace = true
	records, err := reader.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("parse products CSV %s: %w", path, err)
	}
	if len(records) < 2 {
		return nil, fmt.Errorf("products CSV %s must include a header and at least one product", path)
	}

	headers := make(map[string]int, len(records[0]))
	for idx, header := range records[0] {
		headers[strings.ToLower(strings.TrimSpace(header))] = idx
	}

	baseDir := filepath.Dir(path)
	items := make([]ItemInput, 0, len(records)-1)
	for rowIndex, record := range records[1:] {
		row := rowIndex + 2
		item := ItemInput{
			Title:         csvValue(record, headers, "title"),
			Description:   csvValue(record, headers, "description"),
			Brand:         csvValue(record, headers, "brand"),
			Currency:      csvValue(record, headers, "currency"),
			BrandID:       parseIntField(record, headers, "brand_id"),
			SizeID:        parseIntField(record, headers, "size_id"),
			CatalogID:     parseIntField(record, headers, "catalog_id"),
			Price:         parseFloatField(record, headers, "price"),
			PackageSizeID: parseIntField(record, headers, "package_size_id"),
			ColorIDs:      parseIntList(csvValue(record, headers, "color_ids")),
			ConditionIDs:  parseIntList(csvValue(record, headers, "condition_ids")),
			IsUnisex:      parseBoolField(record, headers, "is_unisex"),
		}

		if value := csvValue(record, headers, "isbn"); value != "" {
			item.ISBN = &value
		}
		if value := csvValue(record, headers, "manufacturer"); value != "" {
			item.Manufacturer = &value
		}
		if value := csvValue(record, headers, "manufacturer_labelling"); value != "" {
			item.ManufacturerLabelling = &value
		}
		if value := parseOptionalFloat(record, headers, "measurement_length"); value != nil {
			item.MeasurementLength = value
		}
		if value := parseOptionalFloat(record, headers, "measurement_width"); value != nil {
			item.MeasurementWidth = value
		}

		item.PhotoRefs = parseList(csvValue(record, headers, "photo_urls"))
		imageDir := csvValue(record, headers, "image_dir")
		if imageDir != "" {
			refs, err := photosFromDir(baseDir, imageDir)
			if err != nil {
				return nil, fmt.Errorf("row %d image_dir: %w", row, err)
			}
			item.PhotoRefs = append(item.PhotoRefs, refs...)
		}

		items = append(items, item)
	}

	return items, nil
}

func csvValue(record []string, headers map[string]int, key string) string {
	idx, ok := headers[key]
	if !ok || idx >= len(record) {
		return ""
	}
	return strings.TrimSpace(record[idx])
}

func parseIntField(record []string, headers map[string]int, key string) int64 {
	value := csvValue(record, headers, key)
	if value == "" {
		return 0
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0
	}
	return parsed
}

func parseFloatField(record []string, headers map[string]int, key string) float64 {
	value := csvValue(record, headers, key)
	if value == "" {
		return 0
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0
	}
	return parsed
}

func parseOptionalFloat(record []string, headers map[string]int, key string) *float64 {
	value := csvValue(record, headers, key)
	if value == "" {
		return nil
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return nil
	}
	return &parsed
}

func parseBoolField(record []string, headers map[string]int, key string) bool {
	switch strings.ToLower(csvValue(record, headers, key)) {
	case "1", "true", "yes", "y":
		return true
	default:
		return false
	}
}

func parseList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.FieldsFunc(value, func(r rune) bool {
		return r == ';' || r == '|'
	})
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			values = append(values, part)
		}
	}
	return values
}

func parseIntList(value string) []int64 {
	parts := parseList(value)
	values := make([]int64, 0, len(parts))
	for _, part := range parts {
		parsed, err := strconv.ParseInt(part, 10, 64)
		if err == nil {
			values = append(values, parsed)
		}
	}
	return values
}

func photosFromDir(baseDir, imageDir string) ([]string, error) {
	if !filepath.IsAbs(imageDir) {
		imageDir = filepath.Join(baseDir, imageDir)
	}
	entries, err := os.ReadDir(imageDir)
	if err != nil {
		return nil, err
	}
	refs := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		path := filepath.Join(imageDir, entry.Name())
		if isImagePath(path) {
			refs = append(refs, path)
		}
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("%s contains no supported images", imageDir)
	}
	return refs, nil
}

func isImagePath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return true
	default:
		return false
	}
}

func appendResult(path string, item ItemInput, result *UploadedItem, uploadErr error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	exists := false
	if info, err := os.Stat(path); err == nil && info.Size() > 0 {
		exists = true
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()

	writer := csv.NewWriter(file)
	defer writer.Flush()

	if !exists {
		if err := writer.Write([]string{"timestamp", "title", "status", "item_id", "item_url", "error"}); err != nil {
			return err
		}
	}

	status := "ok"
	itemID := ""
	itemURL := ""
	errText := ""
	if uploadErr != nil {
		status = "error"
		errText = uploadErr.Error()
	} else if result != nil {
		itemID = strconv.FormatInt(result.ID, 10)
		itemURL = result.URL
	}
	return writer.Write([]string{time.Now().Format(time.RFC3339), item.Title, status, itemID, itemURL, errText})
}

func loadProxies(path string) ([]string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%s not found", path)
		}
		return nil, err
	}

	var proxies []string
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Contains(line, "://") {
			proxies = append(proxies, line)
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) == 4 {
			proxies = append(proxies, fmt.Sprintf("http://%s:%s@%s:%s", parts[2], parts[3], parts[0], parts[1]))
			continue
		}
		return nil, fmt.Errorf("unsupported proxy format: %s", line)
	}
	return proxies, nil
}

func downloadPhoto(ctx context.Context, photoRef string) ([]byte, string, string, error) {
	if !strings.HasPrefix(photoRef, "http://") && !strings.HasPrefix(photoRef, "https://") {
		body, err := os.ReadFile(photoRef)
		if err != nil {
			return nil, "", "", fmt.Errorf("read image %s: %w", photoRef, err)
		}
		return body, filepath.Base(photoRef), http.DetectContentType(body), nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, photoRef, nil)
	if err != nil {
		return nil, "", "", err
	}
	req.Header.Set("User-Agent", defaultUserAgent)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", fmt.Errorf("download %s: %w", photoRef, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, "", "", fmt.Errorf("download %s HTTP %d", photoRef, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 15*1024*1024))
	if err != nil {
		return nil, "", "", err
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(body)
	}
	filename := filepath.Base(req.URL.Path)
	if filename == "." || filename == "/" || filename == "" {
		filename = newUUID() + extensionFromContentType(contentType)
	}
	return body, filename, contentType, nil
}

func solveDataDome(ctx context.Context, key, websiteURL, captchaURL, proxy, userAgent string) (string, error) {
	createReq := map[string]any{
		"clientKey": key,
		"task": map[string]any{
			"type":       "DataDomeSliderTask",
			"websiteURL": websiteURL,
			"captchaUrl": captchaURL,
			"proxy":      proxy,
			"userAgent":  userAgent,
		},
	}
	var createResp struct {
		ErrorID          int    `json:"errorId"`
		ErrorCode        string `json:"errorCode"`
		ErrorDescription string `json:"errorDescription"`
		TaskID           string `json:"taskId"`
	}
	if err := capsolverPost(ctx, "https://api.capsolver.com/createTask", createReq, &createResp); err != nil {
		return "", err
	}
	if createResp.ErrorID != 0 {
		return "", fmt.Errorf("capsolver createTask: %s %s", createResp.ErrorCode, createResp.ErrorDescription)
	}
	if createResp.TaskID == "" {
		return "", errors.New("capsolver createTask did not return taskId")
	}

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	timeout := time.NewTimer(2 * time.Minute)
	defer timeout.Stop()

	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timeout.C:
			return "", errors.New("capsolver timeout")
		case <-ticker.C:
			getReq := map[string]any{"clientKey": key, "taskId": createResp.TaskID}
			var getResp struct {
				ErrorID          int    `json:"errorId"`
				ErrorCode        string `json:"errorCode"`
				ErrorDescription string `json:"errorDescription"`
				Status           string `json:"status"`
				Cookie           string `json:"cookie"`
				Solution         struct {
					Cookie string `json:"cookie"`
				} `json:"solution"`
			}
			if err := capsolverPost(ctx, "https://api.capsolver.com/getTaskResult", getReq, &getResp); err != nil {
				return "", err
			}
			if getResp.ErrorID != 0 {
				return "", fmt.Errorf("capsolver getTaskResult: %s %s", getResp.ErrorCode, getResp.ErrorDescription)
			}
			if getResp.Status != "ready" {
				continue
			}
			raw := getResp.Cookie
			if raw == "" {
				raw = getResp.Solution.Cookie
			}
			cookie := cleanDataDomeCookie(raw)
			if cookie == "" {
				return "", fmt.Errorf("capsolver returned no datadome cookie: %s", truncate(raw, 120))
			}
			return cookie, nil
		}
	}
}

func capsolverPost(ctx context.Context, endpoint string, payload any, target any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("%s HTTP %d: %s", endpoint, resp.StatusCode, truncate(string(respBody), 300))
	}
	return json.Unmarshal(respBody, target)
}

func extractCSRF(body []byte) string {
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`CSRF_TOKEN\\?":\s*\\?"([^"\\]+)`),
		regexp.MustCompile(`<meta\s+name="csrf-token"\s+content="([^"]+)"`),
		regexp.MustCompile(`<meta\s+content="([^"]+)"\s+name="csrf-token"`),
		regexp.MustCompile(`"csrfToken"\s*:\s*"([^"]+)"`),
		regexp.MustCompile(`"csrf_token"\s*:\s*"([^"]+)"`),
	}
	for _, re := range patterns {
		if m := re.FindSubmatch(body); len(m) > 1 {
			return string(m[1])
		}
	}
	return ""
}

func extractUploadSessionID(body []byte) string {
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`\\"uploadSessionId\\":\\"([^\\]+)\\"`),
		regexp.MustCompile(`"uploadSessionId"\s*:\s*"([^"]+)"`),
		regexp.MustCompile(`uploadSessionId["\\:]+([^"\\]+)`),
	}
	for _, re := range patterns {
		if m := re.FindSubmatch(body); len(m) > 1 {
			return string(m[1])
		}
	}
	return ""
}

func isDataDomeChallenge(body []byte) bool {
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "captcha-delivery.com") || strings.Contains(lower, "datadome")
}

func extractChallengeURL(body []byte) string {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err == nil {
		if value, ok := raw["url"].(string); ok && strings.Contains(strings.ToLower(value), "captcha-delivery.com") {
			return value
		}
	}
	re := regexp.MustCompile(`https://[^"'\s]+captcha-delivery\.com[^"'\s]+`)
	return re.FindString(string(body))
}

func cleanDataDomeCookie(raw string) string {
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "datadome=") {
		raw = strings.SplitN(raw, "datadome=", 2)[1]
	}
	if idx := strings.Index(raw, ";"); idx >= 0 {
		raw = raw[:idx]
	}
	return strings.TrimSpace(raw)
}

func acceptLanguage(domain string) string {
	switch {
	case strings.Contains(domain, "vinted.co.uk"):
		return "en-GB,en;q=0.9"
	case strings.Contains(domain, "vinted.fr"):
		return "fr-FR,fr;q=0.9,en-US;q=0.8,en;q=0.7"
	case strings.Contains(domain, "vinted.es"):
		return "es-ES,es;q=0.9"
	case strings.Contains(domain, "vinted.it"):
		return "it-IT,it;q=0.9"
	case strings.Contains(domain, "vinted.nl"):
		return "nl-NL,nl;q=0.9"
	case strings.Contains(domain, "vinted.pl"):
		return "pl-PL,pl;q=0.9"
	default:
		return "de-DE,de;q=0.9,en-US;q=0.8,en;q=0.7"
	}
}

func locale(domain string) string {
	switch {
	case strings.Contains(domain, "vinted.fr"):
		return "fr-FR"
	case strings.Contains(domain, "vinted.es"):
		return "es-ES"
	case strings.Contains(domain, "vinted.it"):
		return "it-IT"
	case strings.Contains(domain, "vinted.nl"):
		return "nl-NL"
	case strings.Contains(domain, "vinted.pl"):
		return "pl-PL"
	case strings.Contains(domain, "vinted.co.uk"):
		return "en-GB"
	case strings.Contains(domain, "vinted.com"):
		return "en-US"
	default:
		return "de-DE"
	}
}

func normalizeDomain(domain string) string {
	domain = strings.TrimSpace(domain)
	domain = strings.TrimPrefix(domain, "https://")
	domain = strings.TrimPrefix(domain, "http://")
	domain = strings.TrimPrefix(domain, "www.")
	return strings.TrimSuffix(domain, "/")
}

func delayWithJitter(delay, jitter time.Duration) time.Duration {
	if jitter <= 0 {
		return delay
	}
	return delay + time.Duration(mathrand.Int63n(int64(jitter)+1))
}

func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s", hex.EncodeToString(b[0:4]), hex.EncodeToString(b[4:6]), hex.EncodeToString(b[6:8]), hex.EncodeToString(b[8:10]), hex.EncodeToString(b[10:16]))
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func intEnv(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

func durationEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		return fallback
	}
	return value
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func trimFloat(value float64) any {
	if math.Trunc(value) == value {
		return int64(value)
	}
	return value
}

func maskProxy(proxy string) string {
	parsed, err := url.Parse(proxy)
	if err != nil || parsed.Host == "" {
		return proxy
	}
	return parsed.Scheme + "://" + parsed.Host
}

func escapeQuotes(s string) string {
	return strings.ReplaceAll(s, `"`, `\"`)
}

func extensionFromContentType(contentType string) string {
	contentType = strings.ToLower(contentType)
	switch {
	case strings.Contains(contentType, "jpeg"), strings.Contains(contentType, "jpg"):
		return ".jpg"
	case strings.Contains(contentType, "webp"):
		return ".webp"
	case strings.Contains(contentType, "gif"):
		return ".gif"
	default:
		return ".png"
	}
}
