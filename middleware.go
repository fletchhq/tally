package tally

import (
	"context"
	"net/http"
)

// RefFunc finds the billable of a request, such as the signed-in user's
// team. ok is false when there is none.
type RefFunc func(r *http.Request) (ref BillableRef, ok bool)

func guard(refFromReq RefFunc, onDeny http.Handler, check func(context.Context, BillableRef) (bool, error)) func(http.Handler) http.Handler {
	if onDeny == nil {
		onDeny = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "payment required", http.StatusPaymentRequired)
		})
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ref, ok := refFromReq(r)
			if !ok {
				onDeny.ServeHTTP(w, r)
				return
			}
			allowed, err := check(r.Context(), ref)
			if err != nil {
				http.Error(w, "billing check failed", http.StatusInternalServerError)
				return
			}
			if !allowed {
				onDeny.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RequireSubscription lets a request through when its billable is
// subscribed (see Service.Subscribed). Otherwise onDeny serves it; nil
// answers 402 Payment Required.
func RequireSubscription(svc *Service, refFromReq RefFunc, onDeny http.Handler) func(http.Handler) http.Handler {
	return guard(refFromReq, onDeny, svc.Subscribed)
}

// RequirePlan lets a request through when its billable holds planKey.
func RequirePlan(svc *Service, refFromReq RefFunc, planKey string, onDeny http.Handler) func(http.Handler) http.Handler {
	return guard(refFromReq, onDeny, func(ctx context.Context, ref BillableRef) (bool, error) {
		return svc.OnPlan(ctx, ref, planKey)
	})
}

// RequireFeature lets a request through when a plan its billable holds
// grants feature.
func RequireFeature(svc *Service, refFromReq RefFunc, feature string, onDeny http.Handler) func(http.Handler) http.Handler {
	return guard(refFromReq, onDeny, func(ctx context.Context, ref BillableRef) (bool, error) {
		return svc.Can(ctx, ref, feature)
	})
}
