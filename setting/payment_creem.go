package setting

var CreemEnabled = true
var CreemApiKey = ""
var CreemProducts = "[]"
var CreemTestMode = false
var CreemWebhookSecret = ""

// CreemModerationEnabled gates image/video generation prompts through the CREEM
// moderation API before dispatch. Toggled from the Creem payment-gateway admin tab.
var CreemModerationEnabled = false

// The card processor takes a fixed cut per transaction on top of a percentage,
// which makes the smallest top-ups a loss. These pass that cost to the buyer on
// a CUSTOM amount: the charge is amount*(1+percent)+fixed, while the credit
// granted stays the amount. Both zero means the buyer pays exactly the top-up.
var CreemFeeFixed = 0.5
var CreemFeePercent = 0.0

// Above this the fixed cut is small enough relative to the top-up to absorb, so
// no fee is added. 0 applies the fee to every custom amount.
var CreemFeeThreshold = 2.0

// Partner (Creem affiliate) safeguards. A partner code rides a checkout only for
// an account this many days old with a vouched identity: stolen card top-ups
// pushed through a partner's own link come from fresh accounts.
var CreemAffiliateMinAccountDays = 14

// Monthly referred top-ups (USD) per partner above which its code stops riding
// checkouts until reviewed. 0 disables the cap.
var CreemAffiliateMonthlyCapUSD = 300.0

// Read-only key (affiliates:read) for the partner lookup. The checkout key is
// scoped without it on purpose. Empty falls back to CreemApiKey.
var CreemAffiliateApiKey = ""

// Comma separated partner codes held back, set by a dispute on a referred top-up
// or by hand.
var CreemAffiliateBlockedCodes = ""
