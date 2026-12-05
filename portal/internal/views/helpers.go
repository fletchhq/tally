package views

import "strconv"

func (p Plans) interval() string {
	if p.Yearly {
		return "year"
	}
	return "month"
}

func (p Plans) maxSeats() string {
	if p.Stepper == nil || p.Stepper.Max <= 0 {
		return ""
	}
	return strconv.FormatInt(p.Stepper.Max, 10)
}
