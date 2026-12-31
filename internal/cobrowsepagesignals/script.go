// Package cobrowsepagesignals holds the shared main-frame signal script.
package cobrowsepagesignals

// Script runs in an isolated world and reads bounded visible text plus a
// visible password-field flag. It returns null on a non-web document.
const Script = `(function(){
	// Recheck before touching the body: navigation can follow the frame snapshot.
	if (location.protocol !== "http:" && location.protocol !== "https:") return null;
	var b = document.body;
	var t = b ? String(b.innerText || "") : "";
	var pw = false;
	var els = document.querySelectorAll('input[type=password]');
	for (var i = 0; i < els.length && !pw; i++) {
		var r = els[i].getBoundingClientRect();
		var cs = getComputedStyle(els[i]);
		if (r.width > 0 && r.height > 0 && cs.visibility !== "hidden" && cs.display !== "none") pw = true;
	}
	return {t: t.slice(0, 32768), p: pw};
})()`
