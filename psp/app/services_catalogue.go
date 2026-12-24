package app

import (
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"
)

// The demo billers. Everything here is simulated: the billers are accounts at a demo bank, a bill's
// amount is derived from a hash of what the customer typed, and no real company is involved. The
// table is data: adding a biller is one line here plus its VPA and account in the switch and bank
// configuration (platform/compose/docker-compose.yml, platform/k8s).

// Category is a kind of service and how its customer identifier is checked.
type Category struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Kind    string `json:"kind"` // "bill" (pay what is due), "plan" (pick a recharge plan) or "topup" (choose an amount)
	IDLabel string `json:"idLabel"`
	IDHint  string `json:"idHint"`
	Pattern string `json:"pattern"` // the identifier, upper-cased and without spaces, must match this

	// Rupees (not minor units) a looked-up bill falls between, and the points rule: per ₹100 paid.
	billMin, billMax int64
	perHundred       int64
	re               *regexp.Regexp
}

// Plan is a fixed recharge amount.
type Plan struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Amount   int64  `json:"amount"` // minor units
	Validity string `json:"validity"`
}

// Biller is one demo biller.
type Biller struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	Name     string `json:"name"`
	VPA      string `json:"vpa"`
	Demo     bool   `json:"demo"` // always true: shown as "Demo biller"
	IDLabel  string `json:"idLabel"`
	IDHint   string `json:"idHint"`
	Pattern  string `json:"pattern"`
	Kind     string `json:"kind"`
	Plans    []Plan `json:"plans,omitempty"`
}

// TopupMin and TopupMax bound a FASTag top-up in minor units; the switch's own per-payment limit
// still applies on top.
const (
	TopupMin = 10000
	TopupMax = 200000
)

var categories = []Category{
	{ID: "electricity", Name: "Electricity", Kind: "bill", IDLabel: "Consumer number", IDHint: "8 to 12 digits", Pattern: `^[0-9]{8,12}$`, billMin: 240, billMax: 1850, perHundred: 1},
	{ID: "gas", Name: "Gas", Kind: "bill", IDLabel: "Customer number", IDHint: "8 to 12 digits", Pattern: `^[0-9]{8,12}$`, billMin: 300, billMax: 1400, perHundred: 1},
	{ID: "water", Name: "Water", Kind: "bill", IDLabel: "Connection number", IDHint: "8 to 12 digits", Pattern: `^[0-9]{8,12}$`, billMin: 120, billMax: 900, perHundred: 1},
	{ID: "broadband", Name: "Broadband", Kind: "bill", IDLabel: "Account ID", IDHint: "6 to 12 letters or digits", Pattern: `^[A-Z0-9]{6,12}$`, billMin: 399, billMax: 1499, perHundred: 2},
	{ID: "mobile", Name: "Mobile prepaid", Kind: "plan", IDLabel: "Mobile number", IDHint: "10 digits, starting 6 to 9", Pattern: `^[6-9][0-9]{9}$`, perHundred: 3},
	{ID: "dth", Name: "DTH", Kind: "plan", IDLabel: "Subscriber ID", IDHint: "10 or 11 digits", Pattern: `^[0-9]{10,11}$`, perHundred: 2},
	{ID: "creditcard", Name: "Credit card", Kind: "bill", IDLabel: "Card, last 4 digits", IDHint: "4 digits", Pattern: `^[0-9]{4}$`, billMin: 500, billMax: 1900, perHundred: 1},
	{ID: "fastag", Name: "FASTag", Kind: "topup", IDLabel: "Vehicle number", IDHint: "for example KA01AB1234", Pattern: `^[A-Z]{2}[0-9]{1,2}[A-Z]{1,3}[0-9]{4}$`, perHundred: 2},
}

var mobilePlans = []Plan{
	{ID: "p199", Name: "Basic 1.5 GB a day", Amount: 19900, Validity: "28 days"},
	{ID: "p299", Name: "Standard 2 GB a day", Amount: 29900, Validity: "28 days"},
	{ID: "p479", Name: "Plus 2 GB a day", Amount: 47900, Validity: "56 days"},
	{ID: "p719", Name: "Value 2 GB a day", Amount: 71900, Validity: "84 days"},
	{ID: "p1799", Name: "Annual 2 GB a day", Amount: 179900, Validity: "365 days"},
}

var dthPlans = []Plan{
	{ID: "d250", Name: "Family pack, 1 month", Amount: 25000, Validity: "30 days"},
	{ID: "d490", Name: "Family pack, 2 months", Amount: 49000, Validity: "60 days"},
	{ID: "d720", Name: "Sports pack, 3 months", Amount: 72000, Validity: "90 days"},
	{ID: "d1350", Name: "Family pack, 6 months", Amount: 135000, Validity: "180 days"},
}

// billerRows: category, slug, name. The VPA is slug@beta; every biller's money lands in one demo
// account per category at bank-b (see ServiceBillerConfig in the docs).
var billerRows = [][3]string{
	{"electricity", "sunrise-power", "Sunrise Power"}, {"electricity", "metro-electric", "Metro Electricity Board"}, {"electricity", "greenfield-energy", "Greenfield Energy"},
	{"gas", "cityflame-gas", "CityFlame Gas"}, {"gas", "hearth-piped-gas", "Hearth Piped Gas"}, {"gas", "bluegrid-gas", "BlueGrid Gas"},
	{"water", "riverside-water", "Riverside Water Works"}, {"water", "metro-water", "Metro Water Supply"}, {"water", "clearwell-water", "Clearwell Utilities"},
	{"broadband", "fibernet-home", "FiberNet Home"}, {"broadband", "skylink-broadband", "SkyLink Broadband"}, {"broadband", "lightspeed-isp", "LightSpeed ISP"},
	{"mobile", "zing-mobile", "Zing Mobile"}, {"mobile", "orbit-telecom", "Orbit Telecom"}, {"mobile", "nova-wireless", "Nova Wireless"},
	{"dth", "dishview-dth", "DishView DTH"}, {"dth", "skycast-dth", "SkyCast DTH"}, {"dth", "tatva-play", "Tatva Play"},
	{"creditcard", "alpha-card", "Alpha Bank Card"}, {"creditcard", "summit-card", "Summit Card Services"}, {"creditcard", "harbor-card", "Harbor Credit Card"},
	{"fastag", "tollpass-fastag", "TollPass FASTag"}, {"fastag", "highway-fastag", "Highway Pay FASTag"}, {"fastag", "expressway-fastag", "Expressway FASTag"},
}

// BillerHandle is the VPA handle every demo biller uses; it already maps to the PSP in SWITCH_PSPS.
const BillerHandle = "beta"

var (
	catByID    = map[string]*Category{}
	billerByID = map[string]*Biller{}
	billerList []Biller
	billerVPAs = map[string]bool{}
)

func init() {
	for i := range categories {
		c := &categories[i]
		c.re = regexp.MustCompile(c.Pattern)
		catByID[c.ID] = c
	}
	for _, r := range billerRows {
		c := catByID[r[0]]
		b := Biller{ID: r[1], Category: c.ID, Name: r[2], VPA: r[1] + "@" + BillerHandle, Demo: true,
			IDLabel: c.IDLabel, IDHint: c.IDHint, Pattern: c.Pattern, Kind: c.Kind}
		switch c.ID {
		case "mobile":
			b.Plans = mobilePlans
		case "dth":
			b.Plans = dthPlans
		}
		billerList = append(billerList, b)
		billerVPAs[b.VPA] = true
	}
	for i := range billerList { // after the last append, so the pointers stay valid
		billerByID[billerList[i].ID] = &billerList[i]
	}
}

// Catalogue returns every category and biller.
func Catalogue() ([]Category, []Biller) {
	return append([]Category(nil), categories...), append([]Biller(nil), billerList...)
}

// BillerAccounts returns the switch VPA list and bank account list entries the demo billers need, so
// the configuration files can be checked against the table.
func BillerAccounts() (vpas, accounts []string) {
	seen := map[string]bool{}
	for _, b := range billerList {
		acct := "acct-biller-" + b.Category
		vpas = append(vpas, fmt.Sprintf("%s=bank-b:%s:Demo %s", b.VPA, acct, catByID[b.Category].Name))
		if !seen[acct] {
			seen[acct] = true
			accounts = append(accounts, fmt.Sprintf("%s:Demo %s:0", acct, catByID[b.Category].Name))
		}
	}
	return
}

// NormaliseID upper-cases a customer identifier and removes spaces and hyphens.
func NormaliseID(s string) string {
	return strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(s)))
}

// LookupBiller finds a biller and checks the identifier, returning the cleaned identifier.
func LookupBiller(billerID, identifier string) (*Biller, *Category, string, error) {
	b, ok := billerByID[billerID]
	if !ok {
		return nil, nil, "", fmt.Errorf("%w: unknown biller", ErrInvalid)
	}
	c := catByID[b.Category]
	id := NormaliseID(identifier)
	if !c.re.MatchString(id) {
		return nil, nil, "", fmt.Errorf("%w: %s must be %s", ErrInvalid, strings.ToLower(c.IDLabel), c.IDHint)
	}
	return b, c, id, nil
}

// Bill is a simulated amount due.
type Bill struct {
	BillerID   string `json:"billerId"`
	Biller     string `json:"biller"`
	Identifier string `json:"identifier"`
	Customer   string `json:"customer"`
	Amount     int64  `json:"amount"` // minor units
	DueDay     int    `json:"dueDay"` // day of the month
	Simulated  bool   `json:"simulated"`
	Note       string `json:"note"`
}

var customerNames = []string{"A. Rao", "S. Iyer", "M. Khan", "P. Nair", "R. Gupta", "D. Menon", "K. Singh", "L. Das"}

func billHash(billerID, id string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(billerID + "|" + id))
	return h.Sum64()
}

// FetchBill returns the simulated bill for an identifier. The same biller and identifier always give
// the same bill; nothing about it is real.
func FetchBill(billerID, identifier string) (Bill, error) {
	b, c, id, err := LookupBiller(billerID, identifier)
	if err != nil {
		return Bill{}, err
	}
	if c.Kind != "bill" {
		return Bill{}, fmt.Errorf("%w: %s has no bill to fetch; choose a plan or an amount", ErrInvalid, strings.ToLower(c.Name))
	}
	h := billHash(b.ID, id)
	rupees := c.billMin + int64(h%uint64(c.billMax-c.billMin+1))
	paise := int64((h >> 20) % 100)
	return Bill{BillerID: b.ID, Biller: b.Name, Identifier: id, Customer: customerNames[(h>>8)%uint64(len(customerNames))],
		Amount: rupees*100 + paise, DueDay: 1 + int((h>>12)%28), Simulated: true,
		Note: "Demo biller. This amount is simulated from the number you typed; nobody is owed this money."}, nil
}
