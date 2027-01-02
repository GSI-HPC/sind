// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"time"

	"github.com/chromedp/chromedp"
)

// submitWait is how long a click on the button of a form may take to send
// the run of its action.
const submitWait = 15 * time.Second

// watchRun is a script of the page of an action: it notes that htmx sends
// the run of the action.
const watchRun = `document.addEventListener('htmx:beforeRequest', e => {
	if (e.detail.requestConfig.path.endsWith('/run')) window.sindRunSent = true;
})`

// runSent resolves once htmx sent the run.
const runSent = `new Promise(resolve => {
	const tick = () => window.sindRunSent ? resolve(true) : setTimeout(tick, 50);
	tick();
})`

// checkSubmit types a name on the New cluster page and clicks Create. The
// click takes the focus from the field, and the preview of the command asks
// the server again just before the form is sent: the run must still start.
// The still demo then refuses it, which is no fault here.
func checkSubmit(bctx context.Context, root string) error {
	ctx, cancel := chromedp.NewContext(bctx)
	defer cancel()
	ctx, stop := context.WithTimeout(ctx, tabLoad+submitWait)
	defer stop()
	if err := chromedp.Do(ctx,
		setWindow(1440, 900),
		chromedp.Navigate(root+"/clusters/new"),
		quiet(),
		chromedp.Evaluate[chromedp.Void](watchRun),
		step(Step{Type: "lab", Into: "#act-name"}),
		quiet(),
		step(Step{Click: "#act-ok"}),
	); err != nil {
		return err
	}
	ctx, stop = context.WithTimeout(ctx, submitWait)
	defer stop()
	if err := chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](runSent, chromedp.EvalAwaitPromise)); err != nil {
		return fmt.Errorf("a click on Create after a change of the name starts no run: %w", err)
	}
	return nil
}
