package app

// What each console role may do on the shop API (ADR-046). Reading is open
// to every role; a change names the roles that may make it. A server calling
// with the shop's API key is not a person and is not limited here: the key is
// the shop. A route missing from this table refuses every person, so a new
// route has to be placed here before anyone can use it from the console.
var roleChanges = map[string][]string{
	"POST /gw/v1/orders":                                 {"owner", "admin", "finance", "developer"},
	"POST /gw/v1/sessions":                               {"owner", "admin", "finance", "developer"},
	"POST /gw/v1/acp/checkout_sessions":                  {"owner", "admin", "finance", "developer"},
	"POST /gw/v1/acp/checkout_sessions/{id}":             {"owner", "admin", "finance", "developer"},
	"POST /gw/v1/acp/checkout_sessions/{id}/complete":    {"owner", "admin", "finance", "developer"},
	"POST /gw/v1/acp/checkout_sessions/{id}/cancel":      {"owner", "admin", "finance", "developer"},
	"POST /gw/v1/orders/{id}/cancel":                     {"owner", "admin", "finance", "support"},
	"POST /gw/v1/orders/{id}/refunds":                    {"owner", "admin", "finance"},
	"POST /gw/v1/orders/{id}/webhooks/{delivery}/resend": {"owner", "admin", "developer", "support"},
	"POST /gw/v1/webhooks/test":                          {"owner", "admin", "developer"},
	"POST /gw/v1/links":                                  {"owner", "admin", "finance", "support"},
	"POST /gw/v1/links/{id}/cancel":                      {"owner", "admin", "finance", "support"},
	"POST /gw/v1/keys/rotate":                            {"owner", "admin", "developer"},
	"POST /gw/v1/keys/test":                              {"owner", "admin", "developer"},
	"POST /gw/v1/customers":                              {"owner", "admin", "finance", "support"},
	"POST /gw/v1/customers/{id}":                         {"owner", "admin", "finance", "support"},
	"POST /gw/v1/products":                               {"owner", "admin", "finance"},
	"POST /gw/v1/products/{id}":                          {"owner", "admin", "finance"},
	"POST /gw/v1/billing":                                {"owner", "admin"},
	"POST /gw/v1/activation":                             {"owner", "admin"},
	"POST /gw/v1/brand":                                  {"owner", "admin"},
	"POST /gw/v1/domain":                                 {"owner", "admin"},
	"POST /gw/v1/domain/verify":                          {"owner", "admin"},
	"POST /gw/v1/domain/remove":                          {"owner", "admin"},
	"POST /gw/v1/rules":                                  {"owner", "admin"},
	"POST /gw/v1/apps":                                   {"owner", "admin", "developer"},
	"POST /gw/v1/followups/dismiss":                      {"owner", "admin", "finance", "support"},
	"POST /gw/v1/assistant":                              {"owner", "admin", "finance", "support", "developer"}, // reads only (ADR-072)
	"POST /gw/v1/apps/{id}/uninstall":                    {"owner", "admin"},
	"POST /gw/v1/rules/{id}":                             {"owner", "admin"},
	"POST /gw/v1/rules/{id}/delete":                      {"owner", "admin"},
	"POST /gw/v1/rules/backtest":                         {"owner", "admin", "finance", "developer"},
	"POST /gw/v1/orders/{id}/release":                    {"owner", "admin", "finance"},
	"POST /gw/v1/invoices":                               {"owner", "admin", "finance"},
	"POST /gw/v1/invoices/propose":                       {"owner", "admin", "finance", "support"}, // reads a message; saves nothing (ADR-074)
	"POST /gw/v1/invoices/{id}/issue":                    {"owner", "admin", "finance"},
	"POST /gw/v1/invoices/{id}/void":                     {"owner", "admin", "finance"},
	"POST /gw/v1/invoices/{id}/remind":                   {"owner", "admin", "finance", "support"},
	"POST /gw/v1/bills":                                  {"owner", "admin", "finance"},
	"POST /gw/v1/vendors":                                {"owner", "admin", "finance"},
	"POST /gw/v1/bills/recurring":                        {"owner", "finance"},
	"POST /gw/v1/bills/recurring/{id}/stop":              {"owner", "finance"},
	"POST /gw/v1/balance":                                {"owner", "admin", "finance"},
	"POST /gw/v1/bills/{id}/pay":                         {"owner", "finance"},
	"POST /gw/v1/bills/{id}/decline":                     {"owner", "finance"},
	"POST /gw/v1/plans":                                  {"owner", "admin", "finance"},
	"POST /gw/v1/subscriptions":                          {"owner", "admin", "finance", "support"},
	"POST /gw/v1/subscriptions/{id}/{action}":            {"owner", "admin", "finance"},
	"POST /gw/v1/sellers":                                {"owner", "admin", "finance"},
	"POST /gw/v1/splits/payout":                          {"owner", "admin", "finance"},
	"POST /gw/v1/disputes/{id}/evidence":                 {"owner", "admin", "finance", "support"},
	"POST /gw/v1/keys/restricted":                        {"owner", "admin", "developer"},
	"POST /gw/v1/keys/{id}/revoke":                       {"owner", "admin", "developer"},
	"POST /gw/v1/offers":                                 {"owner", "admin", "finance"},
	"POST /gw/v1/offers/{id}/withdraw":                   {"owner", "admin", "finance"},
	"POST /gw/v1/settings":                               {"owner", "admin"},
	"POST /gw/v1/refund-requests/{id}/approve":           {"owner", "admin", "finance"},
	"POST /gw/v1/refund-requests/{id}/reject":            {"owner", "admin", "finance"},
}

// roleAllows says whether a console role may use the route pattern.
func roleAllows(role, pattern string) bool {
	if len(pattern) > 4 && pattern[:4] == "GET " {
		return true
	}
	for _, r := range roleChanges[pattern] {
		if r == role {
			return true
		}
	}
	return false
}

// RoleCanDo is roleAllows for tests and tools.
func RoleCanDo(role, pattern string) bool { return roleAllows(role, pattern) }
