package github

import (
	"fmt"
	"time"
)

// StatusField holds the Status field metadata for a project.
type StatusField struct {
	FieldID            string
	Options            map[string]string // status name -> option ID
	OrderedOptionNames []string          // option names in API-returned order (first = leftmost column)
	// OptionDetails carries the full option shape (id, color, description) per
	// status name, additively alongside Options/OrderedOptionNames (#1714).
	// updateProjectV2Field's singleSelectOptions input requires color and
	// description on every option, including ones whose id is being echoed
	// back unchanged to preserve item Status assignments — Options alone
	// (id-only) is not enough to safely reconstruct that payload.
	OptionDetails map[string]StatusOption
}

// StatusOption holds one Status field option's full shape, as needed to
// safely echo it back in an updateProjectV2Field repair mutation (#1714).
type StatusOption struct {
	ID          string
	Name        string
	Color       string
	Description string
}

// updateProjectItemStatusMutation is the GraphQL mutation used by UpdateProjectItemStatus.
const updateProjectItemStatusMutation = `
mutation($projectId: ID!, $itemId: ID!, $fieldId: ID!, $optionId: String!) {
  updateProjectV2ItemFieldValue(input: {
    projectId: $projectId,
    itemId: $itemId,
    fieldId: $fieldId,
    value: { singleSelectOptionId: $optionId }
  }) {
    projectV2Item {
      id
      updatedAt
    }
  }
}`

// UpdateProjectItemStatus moves an item to a different status column on the project board.
func (c *Client) UpdateProjectItemStatus(projectID, itemID, statusFieldID, statusOptionID string) error {
	query := updateProjectItemStatusMutation
	vars := map[string]interface{}{
		"projectId": projectID,
		"itemId":    itemID,
		"fieldId":   statusFieldID,
		"optionId":  statusOptionID,
	}

	var result struct {
		Data struct {
			Update struct {
				Item struct {
					UpdatedAt time.Time `json:"updatedAt"`
				} `json:"projectV2Item"`
			} `json:"updateProjectV2ItemFieldValue"`
		} `json:"data"`
	}
	if err := c.graphqlRequest("UpdateProjectItemStatus", query, vars, &result); err != nil {
		return fmt.Errorf("updating status for item %s on project %s: %w", itemID, projectID, err)
	}
	// The project item's own updatedAt is GitHub's stamp for this move (#1945).
	// A payload without one records nothing (graphqlRequest does not expose the
	// Date header, and the local clock is never a substitute).
	c.recordItemWrite(itemID, result.Data.Update.Item.UpdatedAt)
	return nil
}

// archiveProjectItemMutation is the GraphQL mutation used by ArchiveProjectItem.
const archiveProjectItemMutation = `
mutation($projectId: ID!, $itemId: ID!) {
  archiveProjectV2Item(input: {projectId: $projectId, itemId: $itemId}) {
    item { id }
  }
}`

// ArchiveProjectItem archives a project item so it no longer appears in paginated board results.
// Archiving is idempotent — calling it on an already-archived item is a no-op.
func (c *Client) ArchiveProjectItem(projectID, itemID string) error {
	query := archiveProjectItemMutation
	vars := map[string]interface{}{
		"projectId": projectID,
		"itemId":    itemID,
	}

	var result struct{}
	if err := c.graphqlRequest("ArchiveProjectItem", query, vars, &result); err != nil {
		return fmt.Errorf("archiving item %s on project %s: %w", itemID, projectID, err)
	}
	return nil
}

// fetchStatusFieldQuery is the GraphQL query used by FetchStatusField.
const fetchStatusFieldQuery = `
query($projectId: ID!) {
  node(id: $projectId) {
    ... on ProjectV2 {
      field(name: "Status") {
        ... on ProjectV2SingleSelectField {
          id
          options {
            id
            name
            color
            description
          }
        }
      }
    }
  }
}`

// FetchStatusField retrieves the Status field ID and its option IDs for a project.
func (c *Client) FetchStatusField(projectID string) (*StatusField, error) {
	query := fetchStatusFieldQuery
	vars := map[string]interface{}{
		"projectId": projectID,
	}

	var result struct {
		Data struct {
			Node struct {
				Field *struct {
					ID      string `json:"id"`
					Options []struct {
						ID          string `json:"id"`
						Name        string `json:"name"`
						Color       string `json:"color"`
						Description string `json:"description"`
					} `json:"options"`
				} `json:"field"`
			} `json:"node"`
		} `json:"data"`
	}

	if err := c.graphqlRequest("FetchStatusField", query, vars, &result); err != nil {
		return nil, fmt.Errorf("fetching status field for project %s: %w", projectID, err)
	}

	if result.Data.Node.Field == nil || result.Data.Node.Field.ID == "" {
		return nil, fmt.Errorf("project %q has no Status field", projectID)
	}

	sf := &StatusField{
		FieldID:       result.Data.Node.Field.ID,
		Options:       make(map[string]string),
		OptionDetails: make(map[string]StatusOption),
	}
	for _, opt := range result.Data.Node.Field.Options {
		sf.Options[opt.Name] = opt.ID
		sf.OrderedOptionNames = append(sf.OrderedOptionNames, opt.Name)
		sf.OptionDetails[opt.Name] = StatusOption{
			ID:          opt.ID,
			Name:        opt.Name,
			Color:       opt.Color,
			Description: opt.Description,
		}
	}

	return sf, nil
}
