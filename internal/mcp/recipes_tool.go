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
		Licence: r.LicenceNote(), Profile: r.Box.Profile, GPU: r.Box.GPU,
		Secrets: r.Box.Secrets, Volumes: r.Box.Volumes, Batch: r.Batch != nil,
	}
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
