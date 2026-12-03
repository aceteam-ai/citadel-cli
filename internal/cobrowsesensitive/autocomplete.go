// Package cobrowsesensitive holds the browser-side sensitive autocomplete rule
// shared by form snapshots and capture masking.
package cobrowsesensitive

// AutocompleteScript defines sensitiveAC in the current JavaScript scope.
// It follows the autofill token sequence used by the commit snapshot and also
// recognizes payment-card autocomplete fields for capture masking.
const AutocompleteScript = `
function sensitiveAC(ac){
  var toks = String(ac || "").toLowerCase().split(/[ \t\n\f\r]+/).filter(function(x){ return x !== ""; });
  if (toks.length && toks[toks.length - 1] === "webauthn") toks.pop();
  var i = 0;
  if (i < toks.length && toks[i].indexOf("section-") === 0 && toks[i].length > 8) i++;
  if (i < toks.length && (toks[i] === "shipping" || toks[i] === "billing")) i++;
  if (toks.length - i !== 1) return false;
  var f = toks[i];
  return f === "current-password" || f === "new-password" || f === "one-time-code" ||
    (f.indexOf("cc-") === 0 && f.length > 3);
}
`
