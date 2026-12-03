// Package cobrowsesensitive holds browser-side capture and fingerprint rules.
package cobrowsesensitive

// AutocompleteScript defines browser-side field rules. Capture masking covers
// additional sensitive fields, while commit snapshots keep those fields bound
// in the in-page digest unless the original password/one-time-code exclusion
// applies. Neither rule returns the field value to the caller.
const AutocompleteScript = `
function autocompleteFieldToken(ac){
  var toks = String(ac || "").toLowerCase().split(/[ \t\n\f\r]+/).filter(function(x){ return x !== ""; });
  if (toks.length && toks[toks.length - 1] === "webauthn") toks.pop();
  var i = 0;
  if (i < toks.length && toks[i].indexOf("section-") === 0 && toks[i].length > 8) i++;
  if (i < toks.length && (toks[i] === "shipping" || toks[i] === "billing")) i++;
  return toks.length - i === 1 ? toks[i] : "";
}
function sensitiveAC(ac){
  var f = autocompleteFieldToken(ac);
  return f === "current-password" || f === "new-password" || f === "one-time-code" ||
    (f.indexOf("cc-") === 0 && f.length > 3);
}
function fingerprintExcludedField(ty, ac){
  if (String(ty || "").toLowerCase() === "password") return true;
  var f = autocompleteFieldToken(ac);
  return f === "current-password" || f === "new-password" || f === "one-time-code";
}
function sensitiveField(ty, ac, name, id){
  ty = String(ty || "").toLowerCase();
  ac = String(ac || "").toLowerCase();
  if (ty === "password" || sensitiveAC(ac)) return true;
  if (/^(hidden|button|submit|reset|checkbox|radio|file|image|range|color)$/.test(ty)) return false;
  // A browser-supplied autocomplete hint for an ordinary field beats an
  // ambiguous name such as postal_code or country_code.
  if (/(^|\s)(postal-code|bday(?:-[a-z]+)?|tel(?:-[a-z]+)?|address-[a-z-]+|country(?:-name)?)(\s|$)/.test(ac)) return false;
  // Split camelCase before lowercasing, so otpCode and totpPin retain their
  // semantic tokens rather than becoming opaque lowercase words.
  var hint = (String(name || "") + " " + String(id || ""))
    .replace(/([a-z0-9])([A-Z])/g, '$1 $2').toLowerCase();
  var tokens = hint.split(/[^a-z0-9]+/).filter(function(x){ return x !== ""; });
  if (tokens.indexOf("otp") >= 0 || tokens.indexOf("totp") >= 0 ||
      tokens.indexOf("mfa") >= 0 || tokens.indexOf("2fa") >= 0) return true;
  if (/(?:^|[^a-z])one[-_ ]?time(?:[-_ ]?code)?(?:$|[^a-z])/.test(hint)) return true;
  if (/(?:^|[^a-z])(verification|auth)[-_ ]?code(?:$|[^a-z])/.test(hint)) return true;
  // Bare "code" and composite "pin_code" are used for ordinary fields.
  return String(name || "").toLowerCase() === "pin" || String(id || "").toLowerCase() === "pin";
}
`
