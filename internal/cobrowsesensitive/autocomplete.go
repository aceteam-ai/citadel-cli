// Package cobrowsesensitive holds the browser-side sensitive autocomplete rule
// shared by form snapshots and capture masking.
package cobrowsesensitive

// AutocompleteScript defines the shared field rule in the current JavaScript
// scope. Capture masking and commit snapshots must agree about which submitted
// values are sensitive.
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
function sensitiveField(ty, ac, name, id){
  ty = String(ty || "").toLowerCase();
  ac = String(ac || "").toLowerCase();
  if (ty === "password" || sensitiveAC(ac)) return true;
  if (/^(hidden|button|submit|reset|checkbox|radio|file|image|range|color)$/.test(ty)) return false;
  // A browser-supplied autocomplete hint for an ordinary field beats an
  // ambiguous name such as postal_code or country_code.
  if (/(^|\s)(postal-code|bday(?:-[a-z]+)?|tel(?:-[a-z]+)?|address-[a-z-]+|country(?:-name)?)(\s|$)/.test(ac)) return false;
  var hint = (String(name || "") + " " + String(id || "")).toLowerCase();
  var tokens = hint.split(/[^a-z0-9]+/).filter(function(x){ return x !== ""; });
  if (tokens.indexOf("otp") >= 0 || tokens.indexOf("totp") >= 0 ||
      tokens.indexOf("mfa") >= 0 || tokens.indexOf("2fa") >= 0) return true;
  if (/(?:^|[^a-z])one[-_ ]?time(?:[-_ ]?code)?(?:$|[^a-z])/.test(hint)) return true;
  if (/(?:^|[^a-z])(verification|auth)[-_ ]?code(?:$|[^a-z])/.test(hint)) return true;
  // Bare "code" and composite "pin_code" are used for ordinary fields.
  return String(name || "").toLowerCase() === "pin" || String(id || "").toLowerCase() === "pin";
}
`
