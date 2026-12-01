# A tripwire, not a limit: everything here is Always Free, so any actual spend
# at all means something outside the free tier was created. Email on the
# first unit of currency.
resource "oci_budget_budget" "tripwire" {
  count          = var.budget_alert_email == "" ? 0 : 1
  compartment_id = var.tenancy_ocid
  display_name   = "sagarsetu-tripwire"
  description    = "Alert on any spend: the project must stay Always Free."
  amount         = var.budget_amount
  reset_period   = "MONTHLY"
  target_type    = "COMPARTMENT"
  targets        = [var.compartment_ocid]
  freeform_tags  = local.tags
}

resource "oci_budget_alert_rule" "any_spend" {
  count          = var.budget_alert_email == "" ? 0 : 1
  budget_id      = oci_budget_budget.tripwire[0].id
  display_name   = "any-actual-spend"
  type           = "ACTUAL"
  threshold      = 1
  threshold_type = "PERCENTAGE"
  recipients     = var.budget_alert_email
  message        = "SagarSetu: actual spend detected. Something outside Always Free exists in the compartment."
}
