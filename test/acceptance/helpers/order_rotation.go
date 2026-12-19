package acceptancehelpers

import "strings"

// orderNeverFiredMark is how doctor's order-firing-current words an order with
// no recorded firing, whether it grades that ok ("within first cycle") or an
// error ("since controller start"). See classifyOrderFiring in internal/doctor.
const orderNeverFiredMark = ": never fired"

// NeverFiredOrders returns the orders that order-firing-current's detail lines
// list as never fired. The check reads ok while a young controller has not
// dispatched an order yet, so a caller that waits for the first dispatch
// rotation has to read the lines, not the status alone.
func NeverFiredOrders(details []string) []string {
	var names []string
	for _, d := range details {
		if name, _, found := strings.Cut(strings.TrimSpace(d), orderNeverFiredMark); found {
			names = append(names, name)
		}
	}
	return names
}
