package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/beevik/etree"
	"github.com/charmbracelet/bubbles/progress"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/google/uuid"
)

/* ==============================
   Flags & Entrypoint
   ============================== */

var (
	flagRecursive = flag.Bool("recursive", false, "Recurse into subdirectories when PATH is a directory")
	flagOverwrite = flag.Bool("overwrite", false, "Overwrite files in place")
	flagOutput    = flag.String("output", "", "Output directory for processed files (mutually exclusive with --overwrite)")
)

func main() {
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [--recursive] [--overwrite | --output <DIR>] <PATH_TO_FILE_OR_DIR>\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	root := flag.Arg(0)

	// Validate mutually exclusive flags
	if *flagOverwrite && *flagOutput != "" {
		fmt.Fprintln(os.Stderr, "Error: --overwrite and --output are mutually exclusive.")
		os.Exit(2)
	}
	// If output dir provided, ensure it exists (or create)
	if *flagOutput != "" {
		if err := os.MkdirAll(*flagOutput, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "Error creating output dir: %v\n", err)
			os.Exit(1)
		}
	}

	// Collect files to process
	files, err := collectTargetFiles(root, *flagRecursive)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error collecting files: %v\n", err)
		os.Exit(1)
	}
	if len(files) == 0 {
		fmt.Println("No .musicxml or .mxl files found.")
		return
	}

	// Run TUI with progress
	if err := runTUI(files, *flagOverwrite, *flagOutput); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

/* ==============================
   File Discovery
   ============================== */

func collectTargetFiles(path string, recursive bool) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	var out []string

	isTarget := func(name string) bool {
		ext := strings.ToLower(filepath.Ext(name))
		return ext == ".musicxml" || ext == ".mxl"
	}

	if info.IsDir() {
		if recursive {
			err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					return nil
				}
				if isTarget(d.Name()) {
					out = append(out, p)
				}
				return nil
			})
			return out, err
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !e.IsDir() && isTarget(e.Name()) {
				out = append(out, filepath.Join(path, e.Name()))
			}
		}
		return out, nil
	}

	// Single file
	if !isTarget(info.Name()) {
		return nil, nil
	}
	return []string{path}, nil
}

/* ==============================
   Core Processing
   ============================== */

// container.xml structure
type mxlContainer struct {
	Rootfiles struct {
		Rootfile struct {
			FullPath string `xml:"full-path,attr"`
		} `xml:"rootfile"`
	} `xml:"rootfiles"`
}

// processFile reads a .musicxml or .mxl, annotates <note>/<rest>, and writes to destination.
func processFile(inPath string, overwrite bool, outDir string) (string, error) {
	data, err := os.ReadFile(inPath)
	if err != nil {
		return "", fmt.Errorf("read: %w", err)
	}

	lowerExt := strings.ToLower(filepath.Ext(inPath))
	switch lowerExt {
	case ".musicxml":
		annotated, err := annotateMusicXMLBytes(data)
		if err != nil {
			return "", fmt.Errorf("annotate musicxml: %w", err)
		}
		dest := destinationPath(inPath, overwrite, outDir, "_note_ids", ".musicxml")
		if err := os.WriteFile(dest, annotated, 0o644); err != nil {
			return "", fmt.Errorf("write: %w", err)
		}
		return dest, nil

	case ".mxl":
		dest := destinationPath(inPath, overwrite, outDir, "_note_ids", ".mxl")
		if err := rewriteMXLWithAnnotatedScore(data, dest); err != nil {
			return "", fmt.Errorf("rewrite mxl: %w", err)
		}
		return dest, nil
	default:
		return "", fmt.Errorf("unsupported extension: %s", lowerExt)
	}
}

func destinationPath(inPath string, overwrite bool, outDir, suffix, forceExt string) string {
	base := filepath.Base(inPath)
	dir := filepath.Dir(inPath)

	// If writing to an output directory, always place there; otherwise in original dir
	if outDir != "" {
		dir = outDir
	}

	if overwrite && outDir == "" {
		// Keep original path (and original extension) if overwrite true
		return inPath
	}

	// If not overwriting in place, append suffix; keep original extension unless forceExt differs
	name := strings.TrimSuffix(base, filepath.Ext(base))
	ext := filepath.Ext(base)
	if strings.ToLower(ext) != strings.ToLower(forceExt) {
		ext = forceExt
	}
	return filepath.Join(dir, name+suffix+ext)
}

/* ==============================
   XML Annotation
   ============================== */

func annotateMusicXMLBytes(b []byte) ([]byte, error) {
	// Quick XML sanity
	if err := xml.Unmarshal(b, new(interface{})); err != nil {
		return nil, fmt.Errorf("input is not valid XML: %w", err)
	}

	doc := etree.NewDocument()
	if err := doc.ReadFromBytes(b); err != nil {
		return nil, err
	}

	// Add UUIDs to <note> and <rest>
	for _, e := range doc.FindElements("//note") {
		if e.SelectAttr("tracking-id") == nil {
			e.CreateAttr("tracking-id", uuid.NewString())
		}
	}
	for _, e := range doc.FindElements("//rest") {
		if e.SelectAttr("tracking-id") == nil {
			e.CreateAttr("tracking-id", uuid.NewString())
		}
	}

	return doc.WriteToBytes()
}

/* ==============================
   MXL Handling (ZIP)
   ============================== */

// rewriteMXLWithAnnotatedScore reads .mxl bytes, finds META-INF/container.xml -> rootfile,
// annotates that XML, then writes a new .mxl at dest with all entries copied except
// the rootfile replaced by the annotated XML.
func rewriteMXLWithAnnotatedScore(mxlBytes []byte, dest string) error {
	zr, err := zip.NewReader(bytes.NewReader(mxlBytes), int64(len(mxlBytes)))
	if err != nil {
		return fmt.Errorf("zip read: %w", err)
	}

	// Extract container.xml
	var containerFile *zip.File
	for _, f := range zr.File {
		if strings.HasSuffix(strings.ToLower(f.Name), "container.xml") {
			containerFile = f
			break
		}
	}
	if containerFile == nil {
		return fmt.Errorf("MXL missing META-INF/container.xml")
	}

	rc, err := containerFile.Open()
	if err != nil {
		return err
	}
	containerData, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return err
	}

	var c mxlContainer
	if err := xml.Unmarshal(containerData, &c); err != nil {
		return fmt.Errorf("parse container.xml: %w", err)
	}
	if c.Rootfiles.Rootfile.FullPath == "" {
		return fmt.Errorf("container.xml missing rootfile full-path")
	}

	// Read the root score XML
	var scoreFile *zip.File
	for _, f := range zr.File {
		if f.Name == c.Rootfiles.Rootfile.FullPath {
			scoreFile = f
			break
		}
	}
	if scoreFile == nil {
		return fmt.Errorf("rootfile %q not found in MXL", c.Rootfiles.Rootfile.FullPath)
	}

	src, err := scoreFile.Open()
	if err != nil {
		return err
	}
	scoreData, err := io.ReadAll(src)
	src.Close()
	if err != nil {
		return err
	}

	annotated, err := annotateMusicXMLBytes(scoreData)
	if err != nil {
		return err
	}

	// Write new ZIP with all files, replacing the rootfile content
	tmpDest := dest + ".tmp"
	fw, err := os.Create(tmpDest)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(fw)

	// Keep timestamps deterministic-ish/cross-platform friendly
	now := time.Now()

	for _, f := range zr.File {
		hdr := &zip.FileHeader{
			Name:               f.Name,
			Method:             zip.Deflate,
			UncompressedSize64: f.UncompressedSize64,
		}
		// Preserve directory attributes where applicable
		if strings.HasSuffix(f.Name, "/") {
			hdr.SetMode(os.ModeDir | 0o755)
		} else {
			hdr.SetMode(0o644)
		}
		hdr.SetModTime(now)

		w, err := zw.CreateHeader(hdr)
		if err != nil {
			zw.Close()
			fw.Close()
			_ = os.Remove(tmpDest)
			return err
		}

		if f.Name == c.Rootfiles.Rootfile.FullPath {
			if _, err := w.Write(annotated); err != nil {
				zw.Close()
				fw.Close()
				_ = os.Remove(tmpDest)
				return err
			}
			continue
		}

		// Copy other entries
		rc2, err := f.Open()
		if err != nil {
			zw.Close()
			fw.Close()
			_ = os.Remove(tmpDest)
			return err
		}
		_, copyErr := io.Copy(w, rc2)
		rc2.Close()
		if copyErr != nil {
			zw.Close()
			fw.Close()
			_ = os.Remove(tmpDest)
			return copyErr
		}
	}

	if err := zw.Close(); err != nil {
		fw.Close()
		_ = os.Remove(tmpDest)
		return err
	}
	if err := fw.Close(); err != nil {
		_ = os.Remove(tmpDest)
		return err
	}
	// Atomic-ish replace
	return os.Rename(tmpDest, dest)
}

/* ==============================
   Bubble Tea TUI
   ============================== */

type jobResult struct {
	Path string
	Err  error
}

type model struct {
	files     []string
	index     int
	results   []jobResult
	overwrite bool
	outputDir string
	progress  progress.Model
	width     int
	done      bool
	started   bool
}

type tickMsg time.Time
type stepMsg jobResult

func runTUI(files []string, overwrite bool, outputDir string) error {
	m := model{
		files:     files,
		results:   make([]jobResult, 0, len(files)),
		overwrite: overwrite,
		outputDir: outputDir,
		progress:  progress.New(progress.WithDefaultGradient()),
	}

	p := tea.NewProgram(m)
	_, err := p.Run()
	return err
}

func (m model) Init() tea.Cmd {
	return tea.Batch(tick(), processNext(m))
}

func tick() tea.Cmd {
	return tea.Tick(time.Second/10, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func processNext(m model) tea.Cmd {
	if m.index >= len(m.files) {
		return nil
	}
	path := m.files[m.index]
	return func() tea.Msg {
		_, err := processFile(path, m.overwrite, m.outputDir)
		return stepMsg{Path: path, Err: err}
	}
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tickMsg:
		if m.done {
			return m, nil
		}
		return m, tick()

	case stepMsg:
		m.results = append(m.results, jobResult(msg))
		m.index++
		if m.index >= len(m.files) {
			m.done = true
			return m, nil
		}
		return m, processNext(m)

	case tea.KeyMsg:
		switch msg.String() {
		case "q", "esc", "ctrl+c":
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m model) View() string {
	var b strings.Builder
	total := len(m.files)
	done := len(m.results)
	if !m.started && total > 0 {
		m.started = true
	}
	title := "id_notes — annotate MusicXML/MXL <note>/<rest> with unique IDs"
	b.WriteString(title + "\n\n")

	b.WriteString(fmt.Sprintf("Found %d file(s).\n", total))
	if total > 0 {
		ratio := float64(done) / float64(total)
		bar := m.progress.ViewAs(ratio)
		b.WriteString(bar + "\n")
		b.WriteString(fmt.Sprintf("%d / %d processed\n\n", done, total))
	}

	// Show last few results
	show := 5
	start := done - show
	if start < 0 {
		start = 0
	}
	for i := start; i < done; i++ {
		r := m.results[i]
		if r.Err != nil {
			b.WriteString(fmt.Sprintf("× %s  (%v)\n", r.Path, r.Err))
		} else {
			b.WriteString(fmt.Sprintf("✓ %s\n", r.Path))
		}
	}

	if m.done {
		// Summary
		var errs int
		for _, r := range m.results {
			if r.Err != nil {
				errs++
			}
		}
		b.WriteString("\n")
		if errs == 0 {
			b.WriteString("All done! 🎉  Press q to quit.\n")
		} else {
			b.WriteString(fmt.Sprintf("Completed with %d error(s). Press q to quit.\n", errs))
		}
	} else {
		b.WriteString("\nPress q to quit.\n")
	}
	return b.String()
}
