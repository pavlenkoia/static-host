package publication

import (
	"bufio"
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	formsManifestLimit = 1 << 20
	formsPageLimit     = 8 << 20
	formMarker         = "data-site-form"
	offsetMarker       = "data-static-host-form-offset"
	urlEncoded         = "application/x-www-form-urlencoded"
)

var (
	formHint   = regexp.MustCompile(`(?i)data-site-form`)
	offsetHint = regexp.MustCompile(`(?i)data-static-host-form-offset-*`)
)

type siteFormField struct {
	Name     string `json:"name"`
	Label    string `json:"label,omitempty"`
	Type     string `json:"type"`
	Required *bool  `json:"required"`
}

type siteForm struct {
	ID     string          `json:"id"`
	Title  string          `json:"title"`
	Fields []siteFormField `json:"fields"`
}

func validSiteForm(form siteForm) bool {
	if strings.TrimSpace(form.ID) == "" || strings.TrimSpace(form.Title) == "" || len(form.Fields) == 0 {
		return false
	}
	names := make(map[string]struct{}, len(form.Fields))
	for _, field := range form.Fields {
		if strings.TrimSpace(field.Name) == "" || strings.TrimSpace(field.Type) == "" || field.Required == nil {
			return false
		}
		if strings.ContainsAny(field.Label, "\r\n\u0085\u2028\u2029") {
			return false
		}
		if _, exists := names[field.Name]; exists {
			return false
		}
		names[field.Name] = struct{}{}
	}
	return true
}

type formsManifestV1 struct {
	Version int        `json:"version"`
	Forms   []siteForm `json:"forms"`
	// Accepted for compatibility; only the sites_publish argument controls delivery.
	FormsRecipientEmail string `json:"formsRecipientEmail"`
}

type formTag struct {
	start, end int64
	token      html.Token
}

type formPage struct {
	path string
	size int64
	tags []formTag
}

type siteForms struct {
	schemas []siteForm
	pages   []formPage
}

func formRootFile(root, name string) (fs.FileInfo, error) {
	info, err := os.Lstat(filepath.Join(root, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return info, err
}

func compileSiteForms(root, format string) (*siteForms, error) {
	var plan siteForms
	// Inspect forms.json without granting arbitrary legacy files a new size limit.
	manifest, err := formRootFile(root, "forms.json")
	if err != nil {
		return nil, err
	}
	var manifestBytes []byte
	manifestHint := false
	if manifest != nil && manifest.Mode().IsRegular() && manifest.Size() <= formsManifestLimit {
		manifestBytes, err = os.ReadFile(filepath.Join(root, "forms.json"))
		if err != nil {
			return nil, err
		}
		var keys map[string]json.RawMessage
		if json.NewDecoder(bytes.NewReader(manifestBytes)).Decode(&keys) == nil {
			manifestHint = keys["version"] != nil && keys["forms"] != nil
		}
	}
	js, err := formRootFile(root, "site-forms.js")
	if err != nil {
		return nil, err
	}
	css, err := formRootFile(root, "site-forms.css")
	if err != nil {
		return nil, err
	}
	indicated := manifestHint || manifest != nil && js != nil && css != nil
	var schemas map[string]siteForm
	loadManifest := func() error {
		if schemas != nil {
			return nil
		}
		if format != "zip" || manifestBytes == nil || js == nil || css == nil ||
			!js.Mode().IsRegular() || js.Size() == 0 || !css.Mode().IsRegular() || css.Size() == 0 {
			return failure("invalid_site_forms")
		}
		index, err := formRootFile(root, "index.html")
		if err != nil {
			return err
		}
		if index == nil || !index.Mode().IsRegular() {
			return failure("invalid_site_forms")
		}
		var decoded formsManifestV1
		if err := jsonv2.Unmarshal(manifestBytes, &decoded, jsonv2.RejectUnknownMembers(true)); err != nil || decoded.Version != 1 || len(decoded.Forms) == 0 {
			return failure("invalid_site_forms")
		}
		schemas = make(map[string]siteForm, len(decoded.Forms))
		for _, form := range decoded.Forms {
			if !validSiteForm(form) {
				return failure("invalid_site_forms")
			}
			if _, exists := schemas[form.ID]; exists {
				return failure("invalid_site_forms")
			}
			schemas[form.ID] = form
		}
		plan.schemas = decoded.Forms
		return nil
	}
	if indicated {
		if err := loadManifest(); err != nil {
			return nil, err
		}
	}
	seen := make(map[string]struct{})
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		ext := filepath.Ext(path)
		if !entry.Type().IsRegular() || !strings.EqualFold(ext, ".html") && !strings.EqualFold(ext, ".htm") {
			return nil
		}
		page, err := inspectFormPage(path, loadManifest, func(id string) (siteForm, bool) {
			form, ok := schemas[id]
			return form, ok
		}, seen)
		if err != nil || len(page.tags) == 0 {
			return err
		}
		page.path, err = filepath.Rel(root, path)
		if err != nil {
			return err
		}
		plan.pages = append(plan.pages, page)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if schemas == nil {
		return nil, nil
	}
	if len(seen) != len(schemas) {
		return nil, failure("invalid_site_forms")
	}
	return &plan, nil
}

func inspectFormPage(path string, loadManifest func() error, schema func(string) (siteForm, bool), seen map[string]struct{}) (formPage, error) {
	var page formPage
	f, err := os.Open(path)
	if err != nil {
		return page, err
	}
	defer f.Close()
	// MatchReader does not report I/O errors. Record them independently.
	probe := &formProbeReader{Reader: f}
	if !formHint.MatchReader(bufio.NewReader(probe)) || probe.err != nil {
		return page, probe.err
	}
	info, err := f.Stat()
	if err != nil {
		return page, err
	}
	page.size = info.Size()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return page, err
	}
	if page.size > formsPageLimit {
		_, err := scanFormTags(f, true)
		return page, err
	}
	source, err := io.ReadAll(f)
	if err != nil {
		return page, err
	}
	tags, err := scanFormTags(bytes.NewReader(source), false)
	if err != nil {
		return page, err
	}
	// Mark each candidate in a private parser input. DOM order is not source
	// order (e.g. foster parenting in tables), so match by source index.
	marker := offsetMarker
	for _, match := range offsetHint.FindAllIndex(source, -1) {
		if span := match[1] - match[0]; span >= len(marker) {
			marker = offsetMarker + strings.Repeat("-", span-len(offsetMarker)+1)
		}
	}
	var instrumented bytes.Buffer
	var from int64
	if len(tags) != 0 {
		for i, tag := range tags {
			at := tag.start + int64(len("<form"))
			instrumented.Write(source[from:at])
			instrumented.WriteByte(' ')
			instrumented.WriteString(marker)
			instrumented.WriteByte('=')
			instrumented.WriteString(strconv.Itoa(i))
			from = at
		}
	}
	doc, err := html.Parse(io.MultiReader(&instrumented, bytes.NewReader(source[from:])))
	if err != nil {
		return page, failure("invalid_site_forms")
	}
	nodes := make([]*html.Node, len(tags))
	active := make([]bool, len(tags))
	byID := make(map[string]*html.Node)
	var controls []*html.Node
	if !walkFormDOM(doc, false, func(n *html.Node, inert bool) bool {
		if n.Namespace == "" && n.DataAtom == atom.Form {
			if _, marked := formAttribute(n.Attr, formMarker); marked {
				index, _ := formAttribute(n.Attr, marker)
				i, err := strconv.Atoi(index)
				if err != nil || i < 0 || i >= len(tags) || nodes[i] != nil {
					return false
				}
				nodes[i], active[i] = n, !inert
			}
		}
		if !inert {
			if id, ok := formAttribute(n.Attr, "id"); ok && byID[id] == nil {
				byID[id] = n
			}
			if n.Namespace == "" {
				switch n.DataAtom {
				case atom.Input, atom.Select, atom.Textarea, atom.Button:
					controls = append(controls, n)
				}
			}
		}
		return true
	}) {
		return page, failure("invalid_site_forms")
	}
	fieldsByForm := make(map[*html.Node]map[string]htmlFormField)
	for i, n := range nodes {
		if n == nil {
			return page, failure("invalid_site_forms")
		}
		if active[i] {
			fieldsByForm[n] = make(map[string]htmlFormField)
		}
	}
	if len(fieldsByForm) == 0 {
		return page, nil
	}
	if err := loadManifest(); err != nil {
		return page, err
	}
	for _, control := range controls {
		owner := formControlOwner(control, byID)
		if fields := fieldsByForm[owner]; fields != nil && !collectFormControl(control, fields) {
			return page, failure("invalid_site_forms")
		}
	}
	for i, tag := range tags {
		if !active[i] {
			continue
		}
		id, _ := formAttribute(tag.token.Attr, formMarker)
		method, _ := formAttribute(tag.token.Attr, "method")
		enctype, specified := formAttribute(tag.token.Attr, "enctype")
		form, ok := schema(id)
		if !ok || !asciiEqualFold(method, "post") || specified && !asciiEqualFold(enctype, urlEncoded) ||
			!uniqueFormAttributes(source[tag.start:tag.end]) || !matchFormFields(form, fieldsByForm[nodes[i]]) {
			return page, failure("invalid_site_forms")
		}
		seen[id] = struct{}{}
		page.tags = append(page.tags, tag)
	}
	return page, nil
}

type formProbeReader struct {
	io.Reader
	err error
}

func (r *formProbeReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

func scanFormTags(r io.Reader, oversized bool) ([]formTag, error) {
	z := html.NewTokenizer(r)
	var tags []formTag
	var end int64
	for {
		kind := z.Next()
		start := end
		end += int64(len(z.Raw()))
		switch kind {
		case html.ErrorToken:
			if z.Err() == io.EOF {
				return tags, nil
			}
			return nil, z.Err()
		case html.StartTagToken, html.SelfClosingTagToken:
			raw := z.Raw()
			if len(raw) <= len("<form") || !asciiEqualFold(string(raw[1:len("<form")]), "form") ||
				!(htmlSpace(raw[len("<form")]) || raw[len("<form")] == '/' || raw[len("<form")] == '>') ||
				!formHint.Match(raw) {
				continue
			}
			token := z.Token()
			if _, marked := formAttribute(token.Attr, formMarker); !marked {
				continue
			}
			if oversized {
				return nil, failure("invalid_site_forms")
			}
			tags = append(tags, formTag{start: start, end: end, token: token})
		}
	}
}

// The tokenizer discards duplicate attributes. Inspect the raw, already
// tokenized opening tag for the two attributes whose multiplicity matters.
func uniqueFormAttributes(raw []byte) bool {
	raw = raw[len("<form"):]
	var marks, methods int
	for i := 0; i < len(raw); {
		if htmlSpace(raw[i]) || raw[i] == '/' {
			i++
			continue
		}
		if raw[i] == '>' {
			break
		}
		start := i
		i++ // In the before-name state, even an initial '=' starts a name.
		for i < len(raw) && !htmlSpace(raw[i]) && raw[i] != '/' && raw[i] != '>' && raw[i] != '=' {
			i++
		}
		switch {
		case asciiEqualFold(string(raw[start:i]), formMarker):
			marks++
		case asciiEqualFold(string(raw[start:i]), "method"):
			methods++
		}
		for i < len(raw) && htmlSpace(raw[i]) {
			i++
		}
		if i == len(raw) || raw[i] != '=' {
			continue
		}
		i++
		for i < len(raw) && htmlSpace(raw[i]) {
			i++
		}
		if i < len(raw) && (raw[i] == '\'' || raw[i] == '"') {
			quote := raw[i]
			i++
			for i < len(raw) && raw[i] != quote {
				i++
			}
			if i < len(raw) {
				i++
			}
		} else {
			for i < len(raw) && !htmlSpace(raw[i]) && raw[i] != '>' {
				i++
			}
		}
	}
	return marks == 1 && methods == 1
}

func htmlSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func asciiEqualFold(value, lower string) bool {
	if len(value) != len(lower) {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

func formAttribute(attrs []html.Attribute, key string) (string, bool) {
	for _, a := range attrs {
		if a.Namespace == "" && a.Key == key {
			return a.Val, true
		}
	}
	return "", false
}

func walkFormDOM(node *html.Node, inert bool, visit func(*html.Node, bool) bool) bool {
	if node.Type == html.ElementNode && !visit(node, inert) {
		return false
	}
	inert = inert || node.Namespace == "" && node.DataAtom == atom.Template
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if !walkFormDOM(child, inert, visit) {
			return false
		}
	}
	return true
}

func formControlOwner(node *html.Node, byID map[string]*html.Node) *html.Node {
	if id, explicit := formAttribute(node.Attr, "form"); explicit {
		if id != "" {
			return byID[id]
		}
		return nil
	}
	for n := node.Parent; n != nil; n = n.Parent {
		if n.Namespace == "" && n.DataAtom == atom.Form {
			return n
		}
	}
	return nil
}

func disabledFormControl(node *html.Node) bool {
	if _, disabled := formAttribute(node.Attr, "disabled"); disabled {
		return true
	}
	for child, n := node, node.Parent; n != nil; child, n = n, n.Parent {
		if n.Namespace != "" || n.DataAtom != atom.Fieldset {
			continue
		}
		if _, disabled := formAttribute(n.Attr, "disabled"); !disabled {
			continue
		}
		for legend := n.FirstChild; legend != nil; legend = legend.NextSibling {
			if legend.Namespace == "" && legend.DataAtom == atom.Legend {
				if legend == child {
					break
				}
				return true
			}
		}
		if child.Namespace != "" || child.DataAtom != atom.Legend {
			return true
		}
	}
	return false
}

func effectiveInputType(value string) string {
	for _, kind := range [...]string{"hidden", "search", "tel", "url", "email", "password", "date", "month", "week", "time", "datetime-local", "number", "range", "color", "checkbox", "radio", "file", "submit", "image", "reset", "button"} {
		if asciiEqualFold(value, kind) {
			return kind
		}
	}
	return "text"
}

type htmlFormField struct {
	kind     string
	required bool
}

func collectFormControl(n *html.Node, fields map[string]htmlFormField) bool {
	kind := n.Data
	submit := false
	switch n.DataAtom {
	case atom.Input:
		t, _ := formAttribute(n.Attr, "type")
		kind = effectiveInputType(t)
		submit = kind == "submit" || kind == "image"
	case atom.Button:
		t, _ := formAttribute(n.Attr, "type")
		submit = !asciiEqualFold(t, "button") && !asciiEqualFold(t, "reset")
	}
	if submit {
		for _, attr := range [...]string{"formaction", "formmethod", "formenctype"} {
			if _, present := formAttribute(n.Attr, attr); present {
				return false
			}
		}
	}
	if submit || n.DataAtom == atom.Button || kind == "reset" || kind == "button" || disabledFormControl(n) {
		return true
	}
	if kind == "file" {
		return false
	}
	name, _ := formAttribute(n.Attr, "name")
	if name == "" {
		return true
	}
	_, required := formAttribute(n.Attr, "required")
	if previous, exists := fields[name]; exists {
		if previous.kind != "radio" || kind != "radio" {
			return false
		}
		required = required || previous.required
	}
	fields[name] = htmlFormField{kind: kind, required: required}
	return true
}

func matchFormFields(form siteForm, fields map[string]htmlFormField) bool {
	if len(fields) != len(form.Fields) {
		return false
	}
	for _, field := range form.Fields {
		actual := fields[field.Name]
		if actual.kind != field.Type || actual.required != *field.Required {
			return false
		}
	}
	return true
}

func (f *siteForms) setActions(actions map[string]string) (delta, largest int64) {
	actionSizes := make(map[string]int, len(actions))
	for id, action := range actions {
		actionSizes[id] = len(` action=""`) + len(html.EscapeString(action))
	}
	for i := range f.pages {
		page := &f.pages[i]
		var change int64
		for j := range page.tags {
			tag := &page.tags[j]
			id, _ := formAttribute(tag.token.Attr, formMarker)
			attrs := tag.token.Attr[:0]
			for _, attr := range tag.token.Attr {
				if attr.Key != "action" {
					attrs = append(attrs, attr)
				}
			}
			tag.token.Attr = attrs
			change += int64(len(tag.token.String())+actionSizes[id]) - (tag.end - tag.start)
			tag.token.Attr = append(attrs, html.Attribute{Key: "action", Val: actions[id]})
		}
		delta += change
		largest = max(largest, page.size+change)
	}
	return delta, largest
}

func (f *siteForms) rewrite(root string) error {
	for _, page := range f.pages {
		if err := page.rewrite(filepath.Join(root, page.path)); err != nil {
			return err
		}
	}
	return nil
}

func (p formPage) rewrite(path string) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".site-forms-*")
	if err != nil {
		return err
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()
	var pos int64
	for _, tag := range p.tags {
		if _, err := io.CopyN(tmp, src, tag.start-pos); err != nil {
			return err
		}
		if _, err := tmp.WriteString(tag.token.String()); err != nil {
			return err
		}
		if _, err := src.Seek(tag.end, io.SeekStart); err != nil {
			return err
		}
		pos = tag.end
	}
	if _, err := io.CopyN(tmp, src, p.size-pos); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDir(dir)
}
