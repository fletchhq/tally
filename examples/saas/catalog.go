package main

import "github.com/fletchhq/tally"

// Features and limits the app checks. Plans grant them; code asks for them
// by name, never by plan.
const (
	featureMarketReports = "market_reports"
	featureAPI           = "api"
	featureSSO           = "sso"
	limitListings        = "active_listings"
)

// creditsPerTopUp and topUpPrice are the API credit pack sold as a one-off
// payment. Each API call spends one credit.
const creditsPerTopUp = 1000

var topUpPrice = tally.USD(1000)

// billingCatalog is the code-first catalog. tally.SyncCatalog creates the
// matching products and prices at the provider.
func billingCatalog() *tally.Catalog {
	return tally.NewCatalog(
		tally.Plan("starter", "Starter",
			tally.Description("For a solo agent getting organized."),
			tally.Monthly(tally.USD(1900)), tally.Yearly(tally.USD(19000)),
			tally.Limit(limitListings, 25)),
		tally.Plan("pro", "Pro",
			tally.Description("Market reports and API access for a busy agent."),
			tally.TrialDays(14), tally.Popular(),
			tally.Monthly(tally.USD(4900)), tally.Yearly(tally.USD(49000)),
			tally.Limit(limitListings, tally.Unlimited), tally.Features(featureMarketReports, featureAPI)),
		tally.Plan("team", "Team",
			tally.Description("Everything in Pro for a whole brokerage, billed per seat."),
			tally.PerSeat(), tally.MinSeats(3), tally.MaxSeats(50),
			tally.Monthly(tally.USD(1500)), tally.Yearly(tally.USD(15000)),
			tally.Limit(limitListings, tally.Unlimited), tally.Features(featureMarketReports, featureAPI, featureSSO)),
		tally.Plan("api", "API",
			tally.Description("API access only, with usage billed per call."),
			tally.Monthly(tally.USD(900)),
			tally.Metered("api_calls", tally.PerUnit(tally.USD(1)), tally.Meter("api.calls")),
			tally.Features(featureAPI)),
	)
}
