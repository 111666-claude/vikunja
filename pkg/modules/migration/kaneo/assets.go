// Vikunja is a to-do list application to facilitate your life.
// Copyright 2018-present Vikunja and contributors. All rights reserved.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package kaneo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"regexp"
	"strings"

	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/models"
	"code.vikunja.io/api/pkg/modules/migration"
	"code.vikunja.io/api/pkg/notifications"
	"code.vikunja.io/api/pkg/utils"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
	"golang.org/x/net/html"
)

var maxAssetBytes int64 = 64 << 20

func (c *client) download(id string) (*files.File, error) {
	remaining := maxAssetBytes - c.assetBytes
	if remaining <= 0 {
		return nil, &migration.ErrImportBudgetExceeded{Exceeded: "attachment bytes"}
	}
	resp, err := c.request(context.Background(), "/asset/"+id)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	limit := min(remaining, migration.MaxDownloadSize())
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	c.assetBytes += int64(len(data))
	if c.assetBytes > maxAssetBytes {
		return nil, &migration.ErrImportBudgetExceeded{Exceeded: "attachment bytes"}
	}
	if int64(len(data)) > limit {
		return nil, files.ErrFileIsTooLarge{Size: uint64(len(data))}
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("empty attachment")
	}
	_, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	return &files.File{Name: params["filename"], Mime: resp.Header.Get("Content-Type"), Size: uint64(len(data)), FileContent: data}, nil
}

type taskAssets struct {
	c        *converter
	task     *models.TaskWithComments
	attached map[string]bool
}

type assetEmbed struct{ url, name, mime string }

var imageMarkup = regexp.MustCompile(`^!\[((?:\\.|[^\]\\])*)\]\((?:<[^>\n]+>|[^)\s]+)\)`)
var fileMarkup = regexp.MustCompile(`<kaneo-attachment\s+(?:[^>"']|"[^"]*"|'[^']*')*/>`)

func fileEmbed(tag string) assetEmbed {
	tokenizer := html.NewTokenizer(strings.NewReader(tag))
	tokenizer.Next()
	var e assetEmbed
	for _, a := range tokenizer.Token().Attr {
		switch a.Key {
		case "url":
			e.url = a.Val
		case "filename":
			e.name = a.Val
		case "mime-type":
			e.mime = a.Val
		}
	}
	return e
}

func (a *taskAssets) render(md string) (string, error) {
	if !strings.Contains(md, "/api/asset/") && !strings.Contains(md, "<kaneo-attachment") {
		return markdown(md)
	}
	source := []byte(md)
	var out strings.Builder
	last := 0
	replace := func(start, end int, e assetEmbed) error {
		replacement, err := a.reference(e)
		if err != nil {
			return err
		}
		if replacement != "" && start >= last {
			out.WriteString(md[last:start])
			out.WriteString(replacement)
			last = end
		}
		return nil
	}
	// Only actual Markdown nodes are eligible; code samples can contain identical markup.
	err := ast.Walk(parser.New().Parse(source), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.Image:
			start := n.Pos()
			if m := imageMarkup.FindStringSubmatch(md[start:]); m != nil {
				return ast.WalkSkipChildren, replace(start, start+len(m[0]), assetEmbed{url: n.Destination.Value(source), name: m[1]})
			}
		case *ast.RawHTML:
			raw := n.Value.Str(source)
			if fileMarkup.MatchString(raw) {
				pos := n.Value.Index().Start
				return ast.WalkContinue, replace(pos, pos+len(raw), fileEmbed(raw))
			}
		case *ast.HTMLBlock:
			for _, line := range n.Value.Segments() {
				for _, span := range fileMarkup.FindAllStringIndex(md[line.Start:line.Stop], -1) {
					start, end := line.Start+span[0], line.Start+span[1]
					if err := replace(start, end, fileEmbed(md[start:end])); err != nil {
						return ast.WalkStop, err
					}
				}
			}
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		return "", err
	}
	out.WriteString(md[last:])
	return markdown(out.String())
}

func (a *taskAssets) reference(e assetEmbed) (string, error) {
	u, err := url.Parse(e.url)
	if err != nil || (u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https") {
		return "", nil //nolint:nilerr // Leave other URLs in the source Markdown.
	}
	id, ok := strings.CutPrefix(u.Path, a.c.client.assetPath)
	if !ok || !validID.MatchString(id) {
		if e.mime != "" && u.Host != "" {
			return fmt.Sprintf("[%s](<%s>)", notifications.EscapeMarkdown(e.name), notifications.EscapeMarkdown(u.String())), nil
		}
		return "", nil
	}
	if err = a.c.count(1); err != nil {
		return "", err
	}
	file, known := a.c.assets[id]
	if !known {
		file, err = a.c.client.download(id)
		var budgetErr *migration.ErrImportBudgetExceeded
		if errors.As(err, &budgetErr) {
			return "", err
		}
		if err == nil {
			file.Name = utils.TruncateUTF8(cmp.Or(file.Name, e.name, id), 255)
			if file.Mime == "" || file.Mime == "application/octet-stream" {
				file.Mime = cmp.Or(e.mime, file.Mime)
			}
		}
		a.c.assets[id] = file
	}
	if file == nil {
		return "Could not import attachment: " + notifications.EscapeMarkdown(cmp.Or(e.name, id)), nil
	}
	if !a.attached[id] {
		a.c.attachmentBytes += int64(len(file.FileContent))
		if a.c.attachmentBytes > maxAssetBytes {
			return "", &migration.ErrImportBudgetExceeded{Exceeded: "attachment bytes"}
		}
		a.task.Attachments = append(a.task.Attachments, &models.TaskAttachment{File: file})
		a.attached[id] = true
	}
	return "[" + notifications.EscapeMarkdown(file.Name) + "](#attachments-body)", nil
}
