package personalize

import "context"

// WithCollectionPageCleanup serializes collection deletion with page saves.
// The supplied operation removes the collection and its page rows together.
func (e *Engine) WithCollectionPageCleanup(ctx context.Context, remove func() error) error {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	if err := remove(); err != nil {
		return err
	}
	pages, err := e.store.loadPages(context.WithoutCancel(ctx))
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.pages = pages
	e.layoutVer++
	e.mu.Unlock()
	e.notify("layout")
	return nil
}
