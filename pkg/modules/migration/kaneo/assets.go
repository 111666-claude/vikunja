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
	"fmt"
	"mime"
	"net/url"
	"regexp"
	"strings"

	"code.vikunja.io/api/pkg/models"
	"code.vikunja.io/api/pkg/modules/migration"
	"code.vikunja.io/api/pkg/notifications"
	"code.vikunja.io/api/pkg/utils"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
	"golang.org/x/net/html"
)

func (c *client) download(spool *migration.SpooledFiles, id string) (*models.TaskAttachment, error) {
	resp, err := c.request(context.Background(), "/asset/"+id)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	_, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	return spool.Spool(resp.Body, params["filename"], resp.Header.Get("Content-Type"))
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
	attachment, known := a.c.assets[id]
	if !known {
		attachment, err = a.c.client.download(a.c.spool, id)
		// Skipping would drop every attachment on a full or unwritable disk.
		if migration.IsErrSpoolFailed(err) {
			return "", err
		}
		// Spool leaves empty files unregistered, so the insert would drop them.
		if err == nil && attachment.File.Size > 0 {
			file := attachment.File
			file.Name = utils.TruncateUTF8(cmp.Or(file.Name, e.name, id), 255)
			if file.Mime == "" || file.Mime == "application/octet-stream" {
				file.Mime = cmp.Or(e.mime, file.Mime)
			}
		} else {
			attachment = nil
		}
		a.c.assets[id] = attachment
	}
	if attachment == nil {
		return "Could not import attachment: " + notifications.EscapeMarkdown(cmp.Or(e.name, id)), nil
	}
	if !a.attached[id] {
		// Every task gets its own stored copy, even of a shared download.
		size := int64(attachment.File.Size) //nolint:gosec // bounded by files.maxsize
		if size > a.c.storage {
			return "", &migration.ErrImportBudgetExceeded{Exceeded: "storage quota (migration.vikunjafile.maxuserstorage)"}
		}
		a.c.storage -= size
		if known {
			attachment = a.c.spool.Share(attachment)
		}
		a.task.Attachments = append(a.task.Attachments, attachment)
		a.attached[id] = true
	}
	return "[" + notifications.EscapeMarkdown(attachment.File.Name) + "](#attachments-body)", nil
}
