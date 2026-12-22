package mcp

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Sethu-madhav/modalbox/internal/recipe"
)

type recipesArgs struct {
	Name string `json:"name,omitempty"`
}

type recipeInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Status is "untested" until the recipe has been brought up on Modal.
	Status     string   `json:"status"`
	StatusNote string   `json:"status_note"`
	Licence    string   `json:"licence"`
	Profile    string   `json:"profile"`
	GPU        []string `json:"gpu,omitempty"`
	Secrets    []string `json:"secrets,omitempty"`
	Volumes    []string `json:"volumes,omitempty"`
	// Batch reports whether modalbox_run works without a command.
	Batch bool `json:"has_batch_command"`
	// TOML is the whole file, only when one recipe was asked for.
	TOML string `json:"toml,omitempty"`
}

func newRecipeInfo(r *recipe.Recipe) recipeInfo {
	return recipeInfo{
		Name: r.Name, Description: r.Description, Status: r.Status, StatusNote: r.StatusNote,
		Licence: licenceNote(r.Raw), Profile: r.Box.Profile, GPU: r.Box.GPU,
		Secrets: r.Box.Secrets, Volumes: r.Box.Volumes, Batch: r.Batch != nil,
	}
}

// licenceNote returns the paragraph of the recipe's leading comment that
// starts with "Licence:" or "Licences:". Recipes have no licence field; the
// comment is where the built-in ones say it.
func licenceNote(raw []byte) string {
	var words []string
	for _, line := range strings.Split(string(raw), "\n") {
		text, isComment := strings.CutPrefix(strings.TrimSpace(line), "#")
		if !isComment {
			break
		}
		text = strings.TrimSpace(text)
		if len(words) == 0 {
			label, _, found := strings.Cut(text, ":")
			switch strings.ToLower(label) {
			case "licence", "licences", "license", "licenses":
			default:
				continue
			}
			if !found {
				continue
			}
		} else if text == "" {
			break
		}
		words = append(words, text)
	}
	if len(words) == 0 {
		return "The recipe does not say. Check the licences of what it installs."
	}
	return strings.Join(words, " ")
}

func (s *Server) toolRecipes(rawArgs json.RawMessage) toolCallResult {
	var args recipesArgs
	if err := unmarshalStrict(rawArgs, &args); err != nil {
		return toolErrorResult(fmt.Sprintf("invalid arguments: %v", err))
	}
	if strings.TrimSpace(args.Name) != "" {
		// LoadBuiltin, not Load: this tool reads no files.
		if !recipe.IsBuiltinRef(args.Name) {
			return toolErrorResult("name must be a built-in recipe name, not a path")
		}
		r, err := recipe.LoadBuiltin(args.Name)
		if err != nil {
			return toolErrorResult(err.Error())
		}
		info := newRecipeInfo(r)
		info.TOML = string(r.Raw)
		return toolJSONResult(info)
	}
	rs, err := recipe.Builtins()
	if err != nil {
		return toolErrorResult(err.Error())
	}
	infos := make([]recipeInfo, 0, len(rs))
	for _, r := range rs {
		infos = append(infos, newRecipeInfo(r))
	}
	return toolJSONResult(infos)
}
