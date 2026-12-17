package search

import (
	"Rail-Ticket-Notifier/internal/models"
	"Rail-Ticket-Notifier/utils"
	"Rail-Ticket-Notifier/utils/constants"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

const (
	reloginBefore   = time.Hour       // log in again when the JWT has less than this left
	reloginCooldown = 5 * time.Minute // minimum gap between two attempts
)

var lastRelogin time.Time

// reloginIfExpiring logs out and in again when the JWT expires within one hour.
// It returns the auth that the caller must use from now on.
func reloginIfExpiring(auth *models.CapturedAuth, searchUrl string) *models.CapturedAuth {
	expiry, err := tokenExpiry(auth.Authorization)
	if err != nil || time.Until(expiry) > reloginBefore || time.Since(lastRelogin) < reloginCooldown {
		return auth
	}
	lastRelogin = time.Now()

	log.Printf("Token expires at %s. Logging in again...", expiry.Local().Format("02-Jan 3:04 PM"))
	if err := relogin(); err != nil {
		log.Printf("Re-login failed: %v", err)
		return auth
	}
	fresh, err := CaptureAuthFromBrowser(searchUrl)
	if err != nil {
		log.Printf("Failed to capture the new token: %v", err)
		return auth
	}
	saveAuthToFile(fresh)
	return fresh
}

// tokenExpiry reads the "exp" claim from a "Bearer <jwt>" value.
func tokenExpiry(authorization string) (time.Time, error) {
	parts := strings.Split(strings.TrimPrefix(authorization, "Bearer "), ".")
	if len(parts) != 3 {
		return time.Time{}, fmt.Errorf("token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, err
	}
	var claims struct {
		Exp float64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return time.Time{}, err
	}
	if claims.Exp == 0 {
		return time.Time{}, fmt.Errorf("token has no exp claim")
	}
	return time.Unix(int64(claims.Exp), 0), nil
}

// relogin opens a tab, logs out through the profile menu, and clicks Login.
// Chrome autofill supplies the credentials.
func relogin() error {
	const (
		findLogin = `[...document.querySelectorAll('button, input[type="submit"]')]
			.find(b => (b.textContent || b.value || '').trim().toUpperCase() === 'LOGIN' && b.getClientRects().length > 0)`
		// "in" or "out" when the header shows the state, "" while it does not.
		sessionState = `(() => {
			if (document.querySelector('.railway-logged-user')) return 'in';
			const links = [...document.querySelectorAll('a')];
			return links.some(a => a.getAttribute('href') === '/login') ? 'out' : '';
		})()`
		// The clicks run in the page. A popup over the page (the Disclaimer)
		// stops mouse clicks, but not these.
		clickProfile = `(() => {
			const name = document.querySelector('.user-name-text') || document.querySelector('.railway-logged-user');
			if (!name) return false;
			name.click();
			return true;
		})()`
		clickLogout = `(() => {
			const item = [...document.querySelectorAll('.user-dropdown-railway *')]
				.filter(e => e.textContent.trim() === 'Logout').pop();
			if (!item) return false;
			item.click();
			return true;
		})()`
		loggedIn   = `!!document.querySelector('.railway-logged-user')`
		loggedOut  = `!document.querySelector('.railway-logged-user')`
		loginShown = `location.pathname === '/login' && !!(` + findLogin + `)`
		// True when the Login button is enabled and Turnstile has passed. If the
		// page has no Turnstile field, give the check 10 seconds.
		loginReady = `(() => {
			const button = ` + findLogin + `;
			if (!button || button.disabled) return false;
			const turnstile = document.querySelector('[name="cf-turnstile-response"]');
			if (turnstile) return !!turnstile.value;
			window.loginEnabledAt = window.loginEnabledAt || Date.now();
			return Date.now() - window.loginEnabledAt > 10000;
		})()`
		clickLogin = `(() => {
			const button = ` + findLogin + `;
			if (!button || button.disabled) return false;
			button.click();
			return true;
		})()`
		// Page facts for the log when a step fails. No field values.
		pageFacts = `(() => {
			const turnstile = document.querySelector('[name="cf-turnstile-response"]');
			return location.href + ' | tab ' + document.visibilityState + ' | load ' + document.readyState +
				' | turnstile ' + (!turnstile ? 'no field' : turnstile.value ? 'passed' : 'empty') +
				' | buttons: ' + [...document.querySelectorAll('button, input[type="submit"]')].slice(0, 10)
					.map(b => (b.textContent || b.value || '').trim().slice(0, 20) + (b.disabled ? ' (disabled)' : '')).join(', ') +
				' | ' + [...document.querySelectorAll('[class*="user"],[class*="logged"],[class*="logout"]')].slice(0, 15)
					.map(e => e.tagName + '.' + e.getAttribute('class')).join(', ');
		})()`
	)

	allocCtx, cancelAlloc := chromedp.NewRemoteAllocator(context.Background(), utils.GetDebugChromeURL())
	defer cancelAlloc()
	tabCtx, cancelTab := chromedp.NewContext(allocCtx)
	defer cancelTab()
	ctx, cancel := context.WithTimeout(tabCtx, 4*time.Minute)
	defer cancel()

	// step logs its name first, so that the log shows where a run stops.
	step := func(name string, timeout time.Duration, actions ...chromedp.Action) error {
		log.Printf("Re-login: %s...", name)
		stepCtx, cancelStep := context.WithTimeout(ctx, timeout)
		defer cancelStep()
		err := chromedp.Run(stepCtx, actions...)
		if err != nil {
			var facts string
			factsCtx, cancelFacts := context.WithTimeout(ctx, 5*time.Second)
			defer cancelFacts()
			if chromedp.Run(factsCtx, chromedp.Evaluate(pageFacts, &facts)) == nil {
				log.Printf("Re-login: page at failure: %s", facts)
			}
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}
	// until runs the expression each 500 ms until it returns true. It continues
	// when the page changes, and it does not need the tab to be on screen.
	until := func(expression string) chromedp.Action {
		return chromedp.ActionFunc(func(ctx context.Context) error {
			for {
				var ok bool
				if chromedp.Evaluate(expression, &ok).Do(ctx) == nil && ok {
					return nil
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(500 * time.Millisecond):
				}
			}
		})
	}
	// open starts a navigation and does not wait for the full page load.
	// chromedp.Navigate waits for it, and can stop there.
	open := func(url string) chromedp.Action {
		return chromedp.Evaluate(fmt.Sprintf(`location.href = %q`, url), nil)
	}

	// The first Run creates the tab, so it must use ctx and not a step context.
	log.Println("Re-login: open a new tab...")
	if err := chromedp.Run(ctx, page.BringToFront()); err != nil {
		return fmt.Errorf("open a new tab: %w", err)
	}

	var state string
	if err := step("open the home page", 30*time.Second, open(constants.HOME_URL)); err != nil {
		return err
	}
	if err := step("find the profile menu or the Login link", time.Minute,
		until(sessionState+` !== ''`), chromedp.Evaluate(sessionState, &state)); err != nil {
		return err
	}

	if state == "in" {
		if err := step("click the profile menu", 20*time.Second, until(clickProfile)); err != nil {
			return err
		}
		if err := step("click Logout", 20*time.Second, until(clickLogout), until(loggedOut)); err != nil {
			return err
		}
		log.Println("Logged out.")
	}

	if err := step("open the login page", time.Minute,
		open(constants.LOGIN_URL), until(loginShown)); err != nil {
		return err
	}
	if err := step("wait for autofill and Turnstile", 2*time.Minute,
		chromedp.Sleep(2*time.Second),
		// Chrome releases autofilled values to the page only after a real click.
		chromedp.MouseClickXY(5, 5),
		until(loginReady)); err != nil {
		return err
	}
	if err := step("click Login", 40*time.Second, until(clickLogin), until(loggedIn)); err != nil {
		return err
	}
	log.Println("Logged in again.")
	return nil
}
