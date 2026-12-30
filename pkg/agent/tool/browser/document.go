package browser

import (
	"context"
	"errors"
	"fmt"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
)

// mainFrameLoaderID reads the loader ID of the main frame's current document.
// It changes when a navigation loads a new document, and stays the same for a
// fragment or history.pushState navigation and across a back-forward cache
// restore, which keep (or bring back) the same document.
func mainFrameLoaderID(c context.Context) (cdp.LoaderID, error) {
	var loader cdp.LoaderID
	err := runAction(c, func(ac context.Context) error {
		tree, err := page.GetFrameTree().Do(ac)
		if err != nil {
			return err
		}
		if tree == nil || tree.Frame == nil || tree.Frame.LoaderID == "" {
			return errors.New("the main frame has no loader")
		}
		loader = tree.Frame.LoaderID
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("identify the loaded document: %w", err)
	}
	return loader, nil
}
