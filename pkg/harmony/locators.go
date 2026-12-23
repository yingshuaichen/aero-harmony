package harmony

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
)

var validXMLTagPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

// QuoteXPathLiteral safely quotes any string literal for XPath 1.0 expressions.
func QuoteXPathLiteral(s string) string {
	if !strings.Contains(s, "'") {
		return "'" + s + "'"
	}
	if !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}
	parts := strings.Split(s, "'")
	quoted := make([]string, 0, len(parts)*2)
	for i, p := range parts {
		if i > 0 {
			quoted = append(quoted, `"'"`)
		}
		if p != "" {
			quoted = append(quoted, "'"+p+"'")
		}
	}
	return "concat(" + strings.Join(quoted, ",") + ")"
}

// PopulateNodeLocators computes tree-wide uniqueness counts and assigns ID, ByID,
// ByAccessibilityID, ByText, XPath, and SemanticFingerprint on every ArkUI node.
func PopulateNodeLocators(root *protocol.UINode) {
	if root == nil {
		return
	}

	resCounts := make(map[string]int)
	descCounts := make(map[string]int)
	textCounts := make(map[string]int)

	var countWalk func(n *protocol.UINode)
	countWalk = func(n *protocol.UINode) {
		if n.ResourceID != "" {
			resCounts[n.ResourceID]++
		}
		if n.ContentDesc != "" {
			descCounts[n.ContentDesc]++
		}
		if n.Text != "" {
			textCounts[n.Text]++
		}
		for i := range n.Children {
			countWalk(&n.Children[i])
		}
	}
	countWalk(root)

	var populateWalk func(n *protocol.UINode, id, hierPath string)
	populateWalk = func(n *protocol.UINode, id, hierPath string) {
		n.ID = id
		var xpath string
		switch {
		case n.ResourceID != "" && resCounts[n.ResourceID] == 1:
			xpath = "//*[@resource-id=" + QuoteXPathLiteral(n.ResourceID) + "]"
		case n.ContentDesc != "" && descCounts[n.ContentDesc] == 1:
			xpath = "//*[@content-desc=" + QuoteXPathLiteral(n.ContentDesc) + "]"
		case n.Text != "" && textCounts[n.Text] == 1:
			tag := "*"
			if validXMLTagPattern.MatchString(n.ClassName) {
				tag = n.ClassName
			}
			xpath = "//" + tag + "[@text=" + QuoteXPathLiteral(n.Text) + "]"
		default:
			xpath = hierPath
		}

		label := n.Text
		if label == "" {
			label = n.ContentDesc
		}
		n.Locators = protocol.UILocators{
			ByID:                n.ResourceID,
			ByAccessibilityID:   n.ContentDesc,
			ByText:              n.Text,
			XPath:               xpath,
			SemanticFingerprint: fmt.Sprintf("%s|%s|%s|%s", n.PackageName, n.ResourceID, n.ClassName, label),
		}

		classCounters := make(map[string]int, len(n.Children))
		for i := range n.Children {
			child := &n.Children[i]
			child.Index = i
			tag := "*"
			if validXMLTagPattern.MatchString(child.ClassName) {
				tag = child.ClassName
			}
			var childPath string
			if tag == "*" {
				childPath = fmt.Sprintf("%s/*[%d]", hierPath, i+1)
			} else {
				classCounters[tag]++
				childPath = fmt.Sprintf("%s/%s[%d]", hierPath, tag, classCounters[tag])
			}
			populateWalk(child, fmt.Sprintf("%s.%d", id, i), childPath)
		}
	}

	rootHierPath := "/hierarchy"
	if root.ClassName != "" && root.ClassName != "hierarchy" {
		tag := "*"
		if validXMLTagPattern.MatchString(root.ClassName) {
			tag = root.ClassName
		}
		rootHierPath = "/hierarchy/" + tag + "[1]"
	}
	populateWalk(root, "0", rootHierPath)
}

// EnrichCompactSnapshot populates stable compact `#E1..#En` interactive element handles
// and computes a deterministic `SnapshotID` for stale-page popup protection.
func EnrichCompactSnapshot(res *protocol.UIHierarchyResult) {
	if res == nil {
		return
	}
	if res.Root.ID == "" {
		PopulateNodeLocators(&res.Root)
	}

	resCounts := make(map[string]int)
	descCounts := make(map[string]int)
	textCounts := make(map[string]int)
	var countWalk func(n *protocol.UINode)
	countWalk = func(n *protocol.UINode) {
		if n == nil {
			return
		}
		if s := strings.TrimSpace(n.ResourceID); s != "" {
			resCounts[s]++
		}
		if s := strings.TrimSpace(n.ContentDesc); s != "" {
			descCounts[s]++
		}
		if s := strings.TrimSpace(n.Text); s != "" {
			textCounts[s]++
		}
		for i := range n.Children {
			countWalk(&n.Children[i])
		}
	}
	countWalk(&res.Root)

	elements := make([]protocol.CompactUIElement, 0, 64)
	hasher := sha256.New()
	_, _ = fmt.Fprintf(hasher, "%s|%dx%d|%s\n", res.Serial, res.Width, res.Height, res.DumpSource)

	var walk func(n *protocol.UINode)
	walk = func(n *protocol.UINode) {
		if n == nil {
			return
		}
		w := n.Bounds.Right - n.Bounds.Left
		h := n.Bounds.Bottom - n.Bounds.Top
		hasLabel := strings.TrimSpace(n.Text) != "" || strings.TrimSpace(n.ContentDesc) != "" || strings.TrimSpace(n.ResourceID) != ""
		editable := isEditableArkUIClass(n.ClassName)
		interactive := n.Clickable || n.Scrollable || editable || (n.Enabled && hasLabel && len(n.Children) == 0)

		if interactive && w > 0 && h > 0 {
			idx := len(elements) + 1
			ref := fmt.Sprintf("#E%d", idx)
			cx := n.Bounds.Left + w/2
			cy := n.Bounds.Top + h/2

			resID := strings.TrimSpace(n.ResourceID)
			desc := strings.TrimSpace(n.ContentDesc)
			txt := strings.TrimSpace(n.Text)

			strategy := protocol.LocatorXPath
			selector := n.Locators.XPath
			unique := selector != ""
			switch {
			case resID != "" && resCounts[resID] == 1:
				strategy = protocol.LocatorID
				selector = resID
				unique = true
			case desc != "" && descCounts[desc] == 1:
				strategy = protocol.LocatorAccessibilityID
				selector = desc
				unique = true
			case txt != "" && textCounts[txt] == 1:
				strategy = protocol.LocatorText
				selector = txt
				unique = true
			case resID != "":
				strategy = protocol.LocatorID
				selector = resID
				unique = false
			case desc != "":
				strategy = protocol.LocatorAccessibilityID
				selector = desc
				unique = false
			case txt != "":
				strategy = protocol.LocatorText
				selector = txt
				unique = false
			}

			elements = append(elements, protocol.CompactUIElement{
				Ref:                 ref,
				NodeID:              n.ID,
				Text:                txt,
				ContentDesc:         desc,
				ResourceID:          resID,
				ClassName:           n.ClassName,
				Clickable:           n.Clickable || editable,
				Editable:            editable,
				Scrollable:          n.Scrollable,
				Bounds:              n.Bounds,
				CenterX:             cx,
				CenterY:             cy,
				RecommendedStrategy: strategy,
				RecommendedSelector: selector,
				RecommendedUnique:   unique,
			})
			_, _ = fmt.Fprintf(hasher, "%s|%s|%s|%s|%d,%d,%d,%d\n",
				ref, n.ClassName, strings.TrimSpace(n.ResourceID), strings.TrimSpace(n.Text)+"/"+strings.TrimSpace(n.ContentDesc),
				n.Bounds.Left, n.Bounds.Top, n.Bounds.Right, n.Bounds.Bottom)
		}
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	walk(&res.Root)

	res.CompactElements = elements
	sum := hasher.Sum(nil)
	res.SnapshotID = "snap_" + hex.EncodeToString(sum[:8])
}

func isEditableArkUIClass(className string) bool {
	switch strings.TrimSpace(className) {
	case "TextInput", "TextArea", "Search", "RichEditor":
		return true
	}
	lower := strings.ToLower(className)
	return strings.Contains(lower, "textinput") ||
		strings.Contains(lower, "textarea") ||
		strings.Contains(lower, "edittext") ||
		strings.Contains(lower, "richeditor")
}
