package notify

// level is a message's icon: what it asks of its reader.
type level string

const (
	needsYou level = ":red_circle:"          // somebody has to do something
	watch    level = ":large_yellow_circle:" // handled for now; act if it goes on
	info     level = ":large_green_circle:"  // for the record
)

// entry is a kind of message in plain words. do says what to do, and is
// empty when there is nothing to do.
type entry struct {
	level level
	title string
	do    string
}

// guide has every kind the gateway posts; guide_test.go fails on one that
// isn't here.
var guide = map[string]entry{
	"conversion_failed":                {watch, "A 3D conversion failed", "The customer doesn't pay for it. Look into it if it happens again or they write in."},
	"conversion_overdue":               {watch, "A conversion is taking too long", "It may still finish. If it doesn't, check the worker."},
	"conversion_reported":              {needsYou, "A customer reported a slow conversion", "Check the run and answer them."},
	"frames_over_quote":                {watch, "A video had more frames than quoted", "The customer paid the quoted price. A case is open to check the count."},
	"settle_failed":                    {needsYou, "A payment step failed", "Finish it by hand in Stripe."},
	"batch_charge_failed":              {watch, "A card was refused for finished work", "The customer is asked for another card. Follow up if it stays unpaid."},
	"late_refund_failed":               {needsYou, "A refund for a late payment failed", "Refund it by hand in Stripe."},
	"O5":                               {needsYou, "A refund failed", "Open the case and refund it another way."},
	"charge_not_recorded":              {needsYou, "A payment isn't in our records", "Compare it with Stripe."},
	"topup_bonus_failed":               {needsYou, "A top-up bonus wasn't added", "Add it to the balance by hand."},
	"balance_restore_failed":           {needsYou, "Money wasn't put back on a balance", "Put it back by hand."},
	"offsession_config_error":          {needsYou, "Stripe refused a charge because of our setup", "Not the customer's card: other charges may fail the same way. Check the Stripe settings."},
	"blocked_card":                     {watch, "Someone paid with a blocked card", "It is being refunded. Review the account."},
	"refund":                           {info, "Refund sent", ""},
	"auto_refund":                      {info, "Refund sent automatically", ""},
	"stepup_refunded":                  {watch, "A plan upgrade failed and was refunded", "The customer still has the old plan. They may need help to upgrade."},
	"pro_refund_repeat":                {watch, "An account keeps refunding Pro", "Decide whether it can buy again."},
	"invoice_failed":                   {needsYou, "An invoice couldn't be made", "Make it by hand in Stripe."},
	"invoice_total_mismatch":           {needsYou, "An invoice doesn't match its payment", "It was left as a draft. Correct it in Stripe."},
	"invoice_tax_failed":               {needsYou, "An invoice went out without tax", "Check the tax in Stripe."},
	"invoice.finalization_failed":      {needsYou, "Stripe couldn't finish an invoice", "Open it in Stripe."},
	"invoice.overpaid":                 {needsYou, "An invoice was paid too much", "Refund the difference in Stripe."},
	"plan_credit_failed":               {needsYou, "A plan's monthly credit wasn't added", "Check the account's credit. The nightly check only repairs yearly plans."},
	"plan_credit_op_failed":            {needsYou, "A change to a plan's credit failed", "Check the account's credit."},
	"plan_cancel_failed":               {needsYou, "A refunded plan is still running", "Cancel it in Stripe before it renews."},
	"plan_method_not_repointed":        {needsYou, "A plan still charges the old card", "Set the new card on the subscription in Stripe."},
	"plan_change_credit_left":          {needsYou, "A failed plan change left a credit behind", "Remove the pending credit in Stripe."},
	"step_down_lost":                   {needsYou, "A planned downgrade was lost", "Schedule it again, or the customer pays the higher price."},
	"plan_partial_refund":              {info, "A plan was partly refunded", "The customer keeps the plan and its credit."},
	"plan_moved":                       {info, "A plan was moved to another account", ""},
	"plan_restored":                    {info, "A plan was restored from a deleted account", ""},
	"orphan_subscriptions":             {needsYou, "Plans are renewing without an account", "Cancel them in Stripe: nobody can use them."},
	"restore_other_customer":           {watch, "One account has two Stripe customers", "Check which one holds the plan."},
	"rc_grant_failed":                  {needsYou, "A paid plan didn't unlock Pro in the app", "The nightly check tries again. If it is still locked tomorrow, grant it in RevenueCat."},
	"rc_revoke_failed":                 {watch, "An ended plan still unlocks the app", "Remove it in RevenueCat."},
	"rc_attr_retry_failed":             {watch, "The app may offer Pro to someone who has a web plan", "Nothing yet, unless the customer writes in."},
	"rc_attr_retry_failing":            {watch, "The app may offer Pro to someone who has a web plan", "It keeps trying for 7 days."},
	"rc_attr_retry_gave_up":            {needsYou, "The app may offer Pro to someone who has a web plan", "It stopped trying. Set the web_plan attribute in RevenueCat."},
	"promo_regrant_failed":             {needsYou, "Free Pro wasn't given back to a customer", "It tries again every night. If you see this twice, use Restore promotional grants in the admin."},
	"promo_grants_removed":             {info, "Free Pro paused while a payment is in question", ""},
	"promo_grants_restored":            {info, "Free Pro given back", ""},
	"promo_grants_still_held":          {info, "Free Pro stays paused: another payment is in question", ""},
	"promo_grants_kept_removed":        {watch, "Free Pro was taken away after a lost dispute", "To give it back: admin, Restore promotional grants."},
	"sales_contact":                    {needsYou, "Someone wants to talk about a plan", "Answer them by mail."},
	"O1":                               {needsYou, "A case needs you", "Open the case."},
	"O2":                               {needsYou, "A customer is still waiting for you", "Open the case and decide."},
	"O3":                               {needsYou, "A case is due today", "Open the case and decide."},
	"O4":                               {needsYou, "A dispute needs its evidence in 3 days", "Send it, or the money goes back to the customer."},
	"deletion_blocked":                 {watch, "An account can't be deleted yet", "It is tried again. Clear what blocks it if this lasts."},
	"deletion_callback":                {needsYou, "The app's backend missed an account deletion", "Check that the account is gone there too."},
	"main_email_drift":                 {needsYou, "An address change only went halfway", "Set the same address in Firebase and Stripe."},
	"admin_passkey_added":              {needsYou, "A new passkey can open the admin", "Not you? Remove it now."},
	"admin_passkey_removed":            {needsYou, "A passkey was removed from the admin", "Not you? Check the admin's sign-ins now."},
	"admin_passkey_clone_suspected":    {needsYou, "An admin passkey may have been copied", "It was refused. Remove that passkey."},
	"customer_passkey_clone_suspected": {watch, "A customer's passkey may have been copied", "The sign-in was refused. Tell the customer if it happens again."},
	"nightly_needs_you":                {needsYou, "The nightly payment check found something", "Start with the lines above; the full report is in Firestore, reconcile_reports."},
	"nightly_fixed":                    {info, "The nightly payment check fixed something", ""},
	"nightly_clear":                    {info, "Payments are in order", ""},
}
