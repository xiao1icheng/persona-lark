package localkb

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	chunkMaxRunes = 1200
	indexVersion  = 1
)

var (
	cjkRunRe   = regexp.MustCompile(`[\p{Han}]+`)
	asciiTokRe = regexp.MustCompile(`[A-Za-z0-9_./:-]{2,}`)
	headingRe  = regexp.MustCompile(`^#{1,4}\s+(.+)$`)
	stopWords  = map[string]bool{
		"什么": true, "怎么": true, "为什": true, "为什么": true, "哪些": true, "哪个": true,
		"现在": true, "目前": true, "可以": true, "不能": true, "不要": true, "是否": true,
		"如何": true, "我们": true, "你们": true, "他们": true, "这个": true, "那个": true,
		"一个": true, "一下": true, "进行": true, "需要": true, "已经": true, "没有": true,
		"还是": true, "以及": true, "因为": true, "所以": true, "如果": true, "关于": true,
		"相关": true, "通过": true, "使用": true, "问题": true, "处理": true,
		"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
	}
	skipDirs = map[string]bool{
		".git": true, "node_modules": true, "dist": true, "build": true, "target": true, ".next": true, "vendor": true,
	}
)

// Chunk is one indexed Markdown section stored in the incremental local index cache.
type Chunk struct {
	Path      string         `json:"path"`
	Title     string         `json:"title"`
	Heading   string         `json:"heading"`
	Snippet   string         `json:"snippet"`
	TermFreq  map[string]int `json:"tf"`
	TitleFreq map[string]int `json:"ttf"`
	Len       int            `json:"len"`
}

type fileEntry struct {
	MtimeNS int64   `json:"mtime_ns"`
	Size    int64   `json:"size"`
	Chunks  []Chunk `json:"chunks"`
}

type indexFile struct {
	Version int                  `json:"version"`
	Files   map[string]fileEntry `json:"files"`
}

// SearchHit represents one ranked local KB search match.
type SearchHit struct {
	Path    string  `json:"path"`
	Title   string  `json:"title"`
	Heading string  `json:"heading,omitempty"`
	Snippet string  `json:"snippet"`
	Score   float64 `json:"score"`
}

// Tokenize splits mixed Chinese/English queries and documents into CJK bigrams + lowercased ASCII identifiers.
func Tokenize(text string) []string {
	var toks []string
	for _, m := range asciiTokRe.FindAllString(text, -1) {
		k := strings.ToLower(strings.Trim(m, ".:/-"))
		if len(k) >= 2 && !stopWords[k] {
			toks = append(toks, k)
		}
	}
	for _, run := range cjkRunRe.FindAllString(text, -1) {
		rs := []rune(run)
		if len(rs) == 1 {
			toks = append(toks, string(rs))
			continue
		}
		for i := 0; i < len(rs)-1; i++ {
			bi := string(rs[i : i+2])
			if !stopWords[bi] {
				toks = append(toks, bi)
			}
		}
	}
	return toks
}

// Search incrementally syncs Markdown files under roots into cachePath (0600 JSON) and returns top-K BM25 hits.
func Search(roots []string, cachePath, query string, topK int) ([]SearchHit, int, error) {
	if topK <= 0 || topK > 30 {
		topK = 8
	}
	qToks := uniqueTokens(Tokenize(query))
	if len(qToks) == 0 {
		return nil, 0, nil
	}

	idx, err := syncIndexInternal(roots, cachePath)
	if err != nil {
		return nil, 0, err
	}
	return rankIndex(idx, qToks, topK)
}

// SyncIndex incrementally indexes Markdown files under roots into cachePath and returns (fileCount, chunkCount).
func SyncIndex(roots []string, cachePath string) (int, int, error) {
	idx, err := syncIndexInternal(roots, cachePath)
	if err != nil {
		return 0, 0, err
	}
	chunks := 0
	for _, fe := range idx.Files {
		chunks += len(fe.Chunks)
	}
	return len(idx.Files), chunks, nil
}

// SearchCached queries an already-built cachePath without re-walking source directories.
func SearchCached(cachePath, query string, topK int) ([]SearchHit, int, error) {
	if topK <= 0 || topK > 30 {
		topK = 8
	}
	qToks := uniqueTokens(Tokenize(query))
	if len(qToks) == 0 {
		return nil, 0, nil
	}
	idx := loadIndex(cachePath)
	return rankIndex(idx, qToks, topK)
}

func syncIndexInternal(roots []string, cachePath string) (indexFile, error) {
	idx := loadIndex(cachePath)
	discovered := collectMarkdownFiles(roots)
	dirty := false

	// Prune deleted files from cache.
	for path := range idx.Files {
		if !discovered[path] {
			delete(idx.Files, path)
			dirty = true
		}
	}
	// Incrementally re-index new or modified files by (mtime_ns, size).
	for path := range discovered {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() || info.Size() > 2*1024*1024 {
			continue
		}
		prev, ok := idx.Files[path]
		if ok && prev.MtimeNS == info.ModTime().UnixNano() && prev.Size == info.Size() {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil || !utf8.Valid(raw) {
			continue
		}
		idx.Files[path] = fileEntry{
			MtimeNS: info.ModTime().UnixNano(),
			Size:    info.Size(),
			Chunks:  chunkMarkdown(path, string(raw)),
		}
		dirty = true
	}
	if strings.TrimSpace(cachePath) != "" {
		if dirty {
			_ = saveIndex(cachePath, idx)
		} else if _, err := os.Stat(cachePath); os.IsNotExist(err) {
			_ = saveIndex(cachePath, idx)
		}
	}
	return idx, nil
}

func rankIndex(idx indexFile, qToks []string, topK int) ([]SearchHit, int, error) {
	var allChunks []Chunk
	for _, fe := range idx.Files {
		allChunks = append(allChunks, fe.Chunks...)
	}
	if len(allChunks) == 0 {
		return nil, 0, nil
	}

	// Compute corpus DF and average document length for BM25.
	df := map[string]int{}
	totalLen := 0
	for _, c := range allChunks {
		totalLen += c.Len
		for _, qt := range qToks {
			if c.TermFreq[qt] > 0 || c.TitleFreq[qt] > 0 {
				df[qt]++
			}
		}
	}
	avgLen := float64(totalLen) / float64(len(allChunks))
	if avgLen < 1 {
		avgLen = 1
	}
	nDocs := float64(len(allChunks))
	const k1 = 1.5
	const b = 0.75

	var hits []SearchHit
	for _, c := range allChunks {
		var score float64
		for _, qt := range qToks {
			dFreq := df[qt]
			if dFreq == 0 {
				continue
			}
			idf := math.Log((nDocs-float64(dFreq)+0.5)/(float64(dFreq)+0.5) + 1.0)
			if tf := float64(c.TermFreq[qt]); tf > 0 {
				denom := tf + k1*(1-b+b*(float64(c.Len)/avgLen))
				score += idf * (tf * (k1 + 1)) / denom
			}
			// Title / heading exact boost (2.4x) + ASCII identifier exact boost (1.4x)
			if ttf := float64(c.TitleFreq[qt]); ttf > 0 {
				score += idf * 2.4
			}
			if isASCII(qt) && c.TermFreq[qt] > 0 {
				score += idf * 0.6
			}
		}
		if score > 0 {
			hits = append(hits, SearchHit{
				Path:    c.Path,
				Title:   c.Title,
				Heading: c.Heading,
				Snippet: c.Snippet,
				Score:   math.Round(score*100) / 100,
			})
		}
	}
	slices.SortFunc(hits, func(a, b SearchHit) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
	if len(hits) > topK {
		hits = hits[:topK]
	}
	return hits, len(allChunks), nil
}

func collectMarkdownFiles(roots []string) map[string]bool {
	out := map[string]bool{}
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		abs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		info, err := os.Stat(abs)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			if strings.HasSuffix(strings.ToLower(abs), ".md") {
				out[abs] = true
			}
			continue
		}
		_ = filepath.WalkDir(abs, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if p != abs && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
				out[p] = true
			}
			return nil
		})
	}
	return out
}

func chunkMarkdown(path, content string) []Chunk {
	title := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	heading := ""
	var buf strings.Builder
	var chunks []Chunk

	flush := func() {
		body := strings.TrimSpace(buf.String())
		buf.Reset()
		if body == "" {
			return
		}
		bodyToks := Tokenize(body)
		if len(bodyToks) == 0 {
			return
		}
		tf := map[string]int{}
		for _, t := range bodyToks {
			tf[t]++
		}
		ttf := map[string]int{}
		for _, t := range Tokenize(title + " " + heading) {
			ttf[t]++
		}
		snip := body
		if rs := []rune(snip); len(rs) > 220 {
			snip = string(rs[:220]) + "…"
		}
		chunks = append(chunks, Chunk{
			Path:      path,
			Title:     title,
			Heading:   heading,
			Snippet:   strings.ReplaceAll(snip, "\n", " "),
			TermFreq:  tf,
			TitleFreq: ttf,
			Len:       len(bodyToks),
		})
	}

	for _, line := range strings.Split(content, "\n") {
		if m := headingRe.FindStringSubmatch(strings.TrimSpace(line)); len(m) == 2 {
			flush()
			h := strings.TrimSpace(m[1])
			if strings.HasPrefix(strings.TrimSpace(line), "# ") && title == strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)) {
				title = h
			}
			heading = h
			continue
		}
		if buf.Len() > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(line)
		if utf8.RuneCountInString(buf.String()) >= chunkMaxRunes {
			flush()
		}
	}
	flush()
	return chunks
}

func loadIndex(path string) indexFile {
	empty := indexFile{Version: indexVersion, Files: map[string]fileEntry{}}
	if strings.TrimSpace(path) == "" {
		return empty
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return empty
	}
	var idx indexFile
	if json.Unmarshal(b, &idx) != nil || idx.Version != indexVersion || idx.Files == nil {
		return empty
	}
	return idx
}

func saveIndex(path string, idx indexFile) error {
	b, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".kb-idx-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	_ = f.Chmod(0o600)
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func uniqueTokens(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 128 {
			return false
		}
	}
	return true
}
