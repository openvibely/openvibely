package agentskills

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/openvibely/openvibely/pkg/agenttools"
)

// RenderAvailableSkillsMarkdown returns the literal contents of top-level
// skills/SKILLS.md index files (global + project), wrapped with a short
// instruction header and fenced inside <available_skills>...</available_skills>.
// The model uses the index to discover skills and loads their instructions
// through skill_view.
func RenderAvailableSkillsMarkdown(globalRoot, projectRoot string) string {
	return RenderAvailableSkillsMarkdownContext(context.Background(), globalRoot, projectRoot)
}

func RenderAvailableSkillsMarkdownContext(ctx context.Context, globalRoot, projectRoot string) string {
	out, _ := agenttools.RunFileRead(ctx, func(ctx context.Context) (string, error) {
		var sb strings.Builder
		sb.WriteString("## Available Standalone Skills\n\n")
		sb.WriteString("Choose relevant skills using the request and conversation. Load needed instructions with skill_view using the listed handle; reuse instructions still in context.\n\n")
		sb.WriteString("<available_skills>\n")

		wrote := false
		if section := readStandaloneSkillsSection(ctx, globalRoot, "global"); section != "" {
			sb.WriteString(section)
			wrote = true
		}
		if section := readStandaloneSkillsSection(ctx, projectRoot, "project"); section != "" {
			if wrote {
				sb.WriteString("\n")
			}
			sb.WriteString(section)
			wrote = true
		}
		if !wrote {
			sb.WriteString("_No standalone skills indexed in this turn._\n")
		}
		sb.WriteString("</available_skills>\n")
		return sb.String(), nil
	})
	return out
}

// RenderAvailableAgentSkillsMarkdown returns the assigned agent's SKILLS.md
// index from global/project roots for router selection.
func RenderAvailableAgentSkillsMarkdown(globalRoot, projectRoot, agentKey string) string {
	return RenderAvailableAgentSkillsMarkdownContext(context.Background(), globalRoot, projectRoot, agentKey)
}

func RenderAvailableAgentSkillsMarkdownContext(ctx context.Context, globalRoot, projectRoot, agentKey string) string {
	out, _ := agenttools.RunFileRead(ctx, func(ctx context.Context) (string, error) {
		var sb strings.Builder
		sb.WriteString("## Available Assigned-Agent Skills\n\n")
		fmt.Fprintf(&sb, "Choose relevant skills owned by assigned agent `%s` using the request and conversation.\n", strings.TrimSpace(agentKey))
		sb.WriteString("Load needed instructions with skill_view using the listed skill key, for example `maintain_skill_library`. Reuse instructions still in context.\n")
		sb.WriteString("Use `skill_view` only to inspect skills listed for this assigned agent.\n\n")
		sb.WriteString("<available_skills>\n")

		wrote := false
		if section := readAgentSkillsSection(ctx, globalRoot, agentKey, "global"); section != "" {
			sb.WriteString(section)
			wrote = true
		}
		if section := readAgentSkillsSection(ctx, projectRoot, agentKey, "project"); section != "" {
			if wrote {
				sb.WriteString("\n")
			}
			sb.WriteString(section)
			wrote = true
		}
		if !wrote {
			fmt.Fprintf(&sb, "_No skills indexed for assigned agent `%s` in this turn._\n", strings.TrimSpace(agentKey))
		}
		sb.WriteString("</available_skills>\n")
		return sb.String(), nil
	})
	return out
}

func readStandaloneSkillsSection(ctx context.Context, root, scope string) string {
	if root == "" {
		return ""
	}
	skillsDir := filepath.Join(root, SkillsDir)
	return readSkillsIndexSectionFiltered(ctx, SkillsIndexPath(root), skillsDir, "", scope)
}

func readAgentSkillsSection(ctx context.Context, root, agentKey, scope string) string {
	agentKey = strings.TrimSpace(agentKey)
	if root == "" || agentKey == "" {
		return ""
	}
	skillsDir := filepath.Join(root, AgentRootsDir, agentKey, SkillsDir)
	return readSkillsIndexSectionFiltered(ctx, AgentSkillsIndexPath(root, agentKey), skillsDir, agentKey, scope)
}

// filteredIndexBody omits disabled skills and optionally records the effective
// standalone handles for skills_list in the same pass.
func filteredIndexBody(ctx context.Context, indexPath, skillsDir, agentKey string, includePath func(string) bool, handles map[string]bool) (string, error) {
	data, err := agenttools.ReadRegularFile(ctx, indexPath)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	content := string(data)

	type section struct {
		body  string // full text from this ## header to the next
		skill string // bare skill slug (agentKey prefix stripped)
	}

	headerLocs := h2HeaderRegexp.FindAllStringIndex(content, -1)
	headerMatches := h2HeaderRegexp.FindAllStringSubmatch(content, -1)

	var sections []section
	for i, loc := range headerLocs {
		handle := strings.TrimSpace(headerMatches[i][1])
		skill := handle
		if agentKey != "" {
			prefix := agentKey + "/"
			if !strings.HasPrefix(handle, prefix) {
				continue
			}
			skill = strings.TrimPrefix(handle, prefix)
		}
		if strings.Contains(skill, "/") || !isValidSlug(skill) {
			continue
		}
		end := len(content)
		if i+1 < len(headerLocs) {
			end = headerLocs[i+1][0]
		}
		sections = append(sections, section{body: content[loc[0]:end], skill: skill})
	}

	var sb strings.Builder
	for _, sec := range sections {
		absPath := filepath.Join(skillsDir, sec.skill, SkillFile)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if info, err := os.Stat(absPath); err != nil || !info.Mode().IsRegular() {
			continue
		}
		enabled := (includePath == nil || includePath(absPath)) && !skillDisabledOnDisk(ctx, absPath)
		if handles != nil {
			handles[sec.skill] = enabled
		}
		if enabled {
			sb.WriteString(sec.body)
		}
	}
	return sb.String(), nil
}

// readSkillsIndexSectionFiltered reads a SKILLS.md index file and returns only
// the sections for skills that are not disabled on disk, wrapped with a scope
// header. agentKey, when set, constrains matching to the agent's skill handles.
// This prevents disabled skill handles from appearing in the route_task
// available_skills context injection.
func readSkillsIndexSectionFiltered(ctx context.Context, indexPath, skillsDir, agentKey, scope string) string {
	body, err := filteredIndexBody(ctx, indexPath, skillsDir, agentKey, nil, nil)
	if err != nil || body == "" {
		return ""
	}
	var out strings.Builder
	fmt.Fprintf(&out, "### Scope: %s\n\n", scope)
	out.WriteString(strings.TrimSpace(body))
	out.WriteString("\n")
	return out.String()
}

// RenderCatalogMarkdown lists the effective permitted entries once, including
// project overrides, without loading skill instruction bodies.
func RenderCatalogMarkdown(catalog *Catalog) string {
	out, _ := RenderCatalogMarkdownContext(context.Background(), catalog)
	return out
}

func RenderCatalogMarkdownContext(ctx context.Context, catalog *Catalog) (string, error) {
	return agenttools.RunFileRead(ctx, func(ctx context.Context) (string, error) {
		return renderCatalogMarkdown(ctx, catalog), nil
	})
}

func renderCatalogMarkdown(ctx context.Context, catalog *Catalog) string {
	if catalog == nil {
		return ""
	}
	var out strings.Builder
	out.WriteString("## Available skills\n\n")
	indexes := map[string]map[string]string{}
	for _, entry := range catalog.Entries() {
		indexPath := filepath.Join(filepath.Dir(filepath.Dir(entry.AbsolutePath)), SkillsIndexFile)
		if entry.AgentKey != "" {
			indexPath = filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(entry.AbsolutePath))), SkillsIndexFile)
		}
		sections, ok := indexes[indexPath]
		if !ok {
			sections = map[string]string{}
			if ctx.Err() != nil {
				return ""
			}
			data, _ := agenttools.ReadRegularFile(ctx, indexPath)
			content := string(data)
			locs := h2HeaderRegexp.FindAllStringIndex(content, -1)
			matches := h2HeaderRegexp.FindAllStringSubmatch(content, -1)
			for i, loc := range locs {
				end := len(content)
				if i+1 < len(locs) {
					end = locs[i+1][0]
				}
				sections[strings.TrimSpace(matches[i][1])] = strings.TrimSpace(content[loc[1]:end])
			}
			indexes[indexPath] = sections
		}
		key := entry.Handle
		if entry.AgentKey != "" {
			key = entry.AgentKey + "/" + entry.Handle
		}
		fmt.Fprintf(&out, "- `%s` (%s): %s\n", entry.Handle, entry.Source, sections[key])
	}
	return out.String()
}
