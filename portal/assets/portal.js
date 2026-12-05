// tally/portal components for @alpinejs/csp. Templates reference these by
// name only; every one enhances a form or link that already works without
// JavaScript.
document.addEventListener("alpine:init", () => {
  const Alpine = window.Alpine;

  // tallyOpen opens the modal named by data-target in place, instead of
  // following its link to the server-rendered modal page.
  Alpine.data("tallyOpen", () => ({
    open() {
      this.$dispatch("tally-open", this.$root.dataset.target);
    },
  }));

  // tallyModal shows and hides one modal. data-open is set when the server
  // rendered it open; data-back is where closing goes when it was.
  Alpine.data("tallyModal", () => ({
    shown: false,
    init() {
      this.shown = this.$root.hasAttribute("data-open");
    },
    get hidden() {
      return !this.shown;
    },
    onOpen(e) {
      if (e.detail === this.$root.dataset.name) this.shown = true;
    },
    close() {
      if (!this.shown) return;
      const back = this.$root.dataset.back;
      if (back) {
        window.location.assign(back);
        return;
      }
      this.shown = false;
    },
  }));

  // tallyInterval switches the plan picker between monthly and yearly
  // prices without a reload; its links reload with ?interval= without JS.
  Alpine.data("tallyInterval", () => ({
    yearly: false,
    init() {
      this.yearly = this.$root.hasAttribute("data-yearly");
    },
    get monthly() {
      return !this.yearly;
    },
    get interval() {
      return this.yearly ? "year" : "month";
    },
    get monthlyCurrent() {
      return this.yearly ? "false" : "true";
    },
    get yearlyCurrent() {
      return this.yearly ? "true" : "false";
    },
    setMonthly() {
      this.yearly = false;
    },
    setYearly() {
      this.yearly = true;
    },
  }));

  // tallySeats drives the seat stepper and its running total. The number
  // input submits on its own without JS; the server previews the charge.
  Alpine.data("tallySeats", () => ({
    seats: 0,
    current: 0,
    min: 1,
    max: 0,
    unit: 0,
    currency: "USD",
    init() {
      const d = this.$root.dataset;
      this.seats = Number(d.value);
      this.current = Number(d.current);
      this.min = Number(d.min) || 1;
      this.max = Number(d.max) || 0;
      this.unit = Number(d.unit) || 0;
      this.currency = d.currency || "USD";
    },
    get atMin() {
      return this.seats <= this.min;
    },
    get atMax() {
      return this.max > 0 && this.seats >= this.max;
    },
    dec() {
      if (!this.atMin) this.seats -= 1;
    },
    inc() {
      if (!this.atMax) this.seats += 1;
    },
    money(minor) {
      return new Intl.NumberFormat(undefined, { style: "currency", currency: this.currency }).format(minor / 100);
    },
    get summary() {
      const n = Number(this.seats) || 0;
      if (n === this.current) return n + " seats";
      return n + " seats — " + (n > this.current ? "up" : "down") + " from " + this.current;
    },
    get detail() {
      const n = Number(this.seats) || 0;
      const diff = Math.abs(n - this.current);
      const head = diff === 0 ? this.money(this.unit) + " per seat." :
        diff + (diff === 1 ? " seat" : " seats") + (n > this.current ? " added" : " removed") + " at " + this.money(this.unit) + " each.";
      return head + " Total becomes " + this.money(this.unit * n) + ".";
    },
  }));

  // tallyAutoSubmit submits its form when a filter changes.
  Alpine.data("tallyAutoSubmit", () => ({
    submit() {
      this.$root.requestSubmit();
    },
  }));
});
