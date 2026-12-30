# Co-browse device presets and full-page screenshots

Check that the session status reports `device_presets: device_presets_v1` first.
The `capabilities` action lists `device_presets_v1` in `features`.

`COBROWSE_SESSION` with `action: set_device` takes `session_id`, `device` and an
optional `target_id`. `device` is `iphone`, `pixel`, `ipad` or `desktop`. A preset
sets the viewport size, device scale factor, mobile flag, user agent and touch
support. `desktop` clears the emulation, and also a size set with `set_viewport`.
Setting a viewport replaces a preset. Status `device` names the preset of the
active page.

The preset applies to one page and survives navigation in it. The page is not
reloaded, so navigate again if the site must see the new user agent in its
request.

`action: screenshot` accepts `full_page: true`, which captures the whole
scrollable page. A page too large for the screenshot limits is scaled down to
fit, never cut.

Click and scroll coordinates use the status `viewport`, not image pixels. The two
differ on a full-page image, and under a mobile preset on a page without a
viewport meta tag.
