package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const appVersion = "v1.10.1"

// ---------- 日期/月份输入归一化 ----------
// 接受 20261015、2026-10-15、2026/10/15、2026.10.15，统一成 2026-10-15
// 接受 202610、2026-10、2026/10，统一成 2026-10

func digitsOnly(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func normalizeDateInput(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	d := digitsOnly(s)
	if len(d) == 8 {
		v := d[0:4] + "-" + d[4:6] + "-" + d[6:8]
		if _, err := time.Parse("2006-01-02", v); err == nil {
			return v
		}
		return v
	}
	if len(d) == 6 {
		// 202610 当日期输：当月1号，调用方按月份用时再处理
		return d[0:4] + "-" + d[4:6] + "-01"
	}
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, ".", "-")
	parts := strings.Split(s, "-")
	if len(parts) == 3 {
		y := parts[0]
		m := parts[1]
		dd := parts[2]
		if len(m) == 1 {
			m = "0" + m
		}
		if len(dd) == 1 {
			dd = "0" + dd
		}
		v := y + "-" + m + "-" + dd
		if _, err := time.Parse("2006-01-02", v); err == nil {
			return v
		}
		return v
	}
	if len(parts) == 2 {
		m := parts[1]
		if len(m) == 1 {
			m = "0" + m
		}
		return parts[0] + "-" + m + "-01"
	}
	return s
}

func normalizeMonthInput(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	d := digitsOnly(s)
	if len(d) == 6 {
		m, _ := strconv.Atoi(d[4:6])
		if m < 1 || m > 12 {
			return ""
		}
		return d[0:4] + "-" + d[4:6]
	}
	if len(d) == 4 {
		return ""
	}
	v := normalizeDateInput(s)
	if len(v) >= 7 {
		mm := v[5:7]
		mi, _ := strconv.Atoi(mm)
		if mi < 1 || mi > 12 {
			return ""
		}
		return v[0:7]
	}
	return ""
}

func monthRange(m string) (string, string) {
	t, _ := time.Parse("2006-01-02", m+"-01")
	return m + "-01", t.AddDate(0, 1, -1).Format("2006-01-02")
}

func validDate(s string) bool {
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

// ---------- 数据模型 ----------

type Product struct {
	PartNo        string  `json:"partNo"`
	Name          string  `json:"name"`
	BarrelsPerBox int     `json:"barrelsPerBox"`
	KgPerBox      float64 `json:"kgPerBox"`
}

type Settings struct {
	Rate       float64  `json:"rate"`       // 元/吨
	Multiplier float64  `json:"multiplier"` // 1.5
	PalletFee  float64  `json:"palletFee"`  // 元/块
	Holidays   []string `json:"holidays"`   // YYYY-MM-DD 节假日清单
	BackupDir  string   `json:"backupDir"`  // 备份文件夹，留空 = exe 旁边的“备份”文件夹
}

type Record struct {
	ID        int     `json:"id"`
	Date      string  `json:"date"`     // YYYY-MM-DD
	Type      string  `json:"type"`     // 入库 / 出库
	PartNo    string  `json:"partNo"`   // 零件号
	Product   string  `json:"product"`  // 物料名称
	ProdDate  string  `json:"prodDate"` // 生产日期 YYYY-MM-DD
	Boxes     int     `json:"boxes"`    // 箱数
	Time      string  `json:"time"`     // 可选 HH:MM，用于判断17:30后
	IsExtra   bool    `json:"isExtra"`  // 是否按1.5倍（周日/节假日/17:30后）
	OrderNo   string  `json:"orderNo"`  // 单号
	Pallets   int     `json:"pallets"`  // 托盘数（出库）
	Note      string  `json:"note"`     // 备注
	Barrels   int     `json:"barrels"`  // 自动
	Weight    float64 `json:"weight"`   // 自动，吨
	Fee       float64 `json:"fee"`      // 自动，装卸费
	PalletAmt float64 `json:"palletAmt"`
}

type Data struct {
	Products []Product         `json:"products"`
	Settings Settings          `json:"settings"`
	Records  []Record          `json:"records"`
	InvNotes map[string]string `json:"invNotes"`
	NextID   int               `json:"nextId"`
}

type InvRow struct {
	PartNo     string `json:"partNo"`
	Product    string `json:"product"`
	ProdDate   string `json:"prodDate"`
	InBoxes    int    `json:"inBoxes"`
	InBarrels  int    `json:"inBarrels"`
	OutBoxes   int    `json:"outBoxes"`
	OutBarrels int    `json:"outBarrels"`
	BalBoxes   int    `json:"balBoxes"`
	BalBarrels int    `json:"balBarrels"`
	Status     string `json:"status"`
	Note       string `json:"note"`
}

var dataFile string
var db Data

func productMap() map[string]Product {
	m := map[string]Product{}
	for _, p := range db.Products {
		m[p.Name] = p
	}
	return m
}

// 按零件号或物料名称找到产品（零件号优先）
func resolveProduct(id string) (Product, bool) {
	id = strings.TrimSpace(id)
	for _, p := range db.Products {
		if p.PartNo == id {
			return p, true
		}
	}
	if p, ok := productMap()[id]; ok {
		return p, true
	}
	return Product{}, false
}

// 取一条记录对应的产品规格：零件号优先；只有老数据没有零件号时才按名称兜底。
// 之前是按名称查，同名不同零件号时会互相串规格、串库存、串费用。
func specFor(r *Record) (Product, bool) {
	for _, p := range db.Products {
		if p.PartNo != "" && p.PartNo == r.PartNo {
			return p, true
		}
	}
	if p, ok := productMap()[r.Product]; ok {
		return p, true
	}
	return Product{}, false
}

func partNoFor(name string) string {
	if p, ok := productMap()[name]; ok {
		return p.PartNo
	}
	return ""
}

func isHoliday(d string) bool {
	for _, h := range db.Settings.Holidays {
		if h == d {
			return true
		}
	}
	return false
}

// 根据日期+时间判断是否加倍：周日、节假日、17:30以后
func calcExtra(date, tm string, manual bool) bool {
	if manual {
		return true
	}
	if t, err := time.Parse("2006-01-02", date); err == nil && t.Weekday() == time.Sunday {
		return true
	}
	if isHoliday(date) {
		return true
	}
	if tm != "" {
		parts := strings.Split(tm, ":")
		if len(parts) == 2 {
			h, _ := strconv.Atoi(parts[0])
			mi, _ := strconv.Atoi(parts[1])
			if h*60+mi >= 17*60+30 {
				return true
			}
		}
	}
	return false
}

func derive(r *Record) {
	if p, ok := specFor(r); ok {
		r.Barrels = r.Boxes * p.BarrelsPerBox
		r.Weight = float64(r.Boxes) * p.KgPerBox / 1000.0
		fee := r.Weight * db.Settings.Rate
		if r.IsExtra {
			fee = fee * db.Settings.Multiplier
		}
		r.Fee = fee
	}
	if r.Type == "出库" {
		r.PalletAmt = float64(r.Pallets) * db.Settings.PalletFee
	} else {
		r.PalletAmt = 0
	}
}

func deriveAll() {
	for i := range db.Records {
		derive(&db.Records[i])
	}
}

func save() error {
	deriveAll()
	b, err := json.MarshalIndent(db, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(dataFile, b, 0644); err != nil {
		return err
	}
	// data.json 保存完成后再复制一份保险副本，下次保存时覆盖。
	// 如果这次保存中途断电写坏了 data.json，保险副本里还是上一次保存好的数据。
	// 副本写失败不影响本次保存，只记一条日志。
	if rb, err := os.ReadFile(dataFile); err == nil {
		if err := os.WriteFile(dataFile+".bak", rb, 0644); err != nil {
			log.Println("保险副本写入失败（数据本身已保存）：", err)
		}
	}
	return nil
}

func seed() Data {
	products := []Product{
		{PartNo: "08880-83680", Name: "丰田纯牌/SN/CF 5W-40 汽油机油 1L/1L塑", BarrelsPerBox: 24, KgPerBox: 26.88},
		{PartNo: "08880-83687", Name: "丰田纯牌/SN/CF 5W-30 汽油机油 4L/4L塑", BarrelsPerBox: 6, KgPerBox: 23.1},
		{PartNo: "08880-83686", Name: "丰田纯牌/SN/GF-5 5W-20 汽油机油 200L钢", BarrelsPerBox: 1, KgPerBox: 186.8},
		{PartNo: "08880-84052", Name: "丰田纯牌SP/GF-6A 0W-20 汽油机油 200L", BarrelsPerBox: 1, KgPerBox: 186.8},
		{PartNo: "08880-84050", Name: "丰田纯牌SP/GF-6A 0W-20 汽油机油 4L/4L塑", BarrelsPerBox: 6, KgPerBox: 21.84},
		{PartNo: "08880-83684", Name: "丰田纯牌/SN/GF-5 5W-20 汽油机油 4L/4L塑", BarrelsPerBox: 6, KgPerBox: 23.04},
		{PartNo: "08880-83689", Name: "丰田纯牌/SN/CF 10W-30 汽油机油 4L/4L塑", BarrelsPerBox: 6, KgPerBox: 23.4},
	}
	// 物料名称简写，方便写种子数据
	p40 := products[0].Name
	p30 := products[1].Name
	p20steel := products[2].Name
	p0w200 := products[3].Name
	p0w4 := products[4].Name
	p20 := products[5].Name
	p10w := products[6].Name
	mk := func(id int, date, typ, prod, prodDate string, boxes int, order string, pallets int, note string) Record {
		pn := ""
		for _, pp := range products {
			if pp.Name == prod {
				pn = pp.PartNo
			}
		}
		return Record{ID: id, Date: date, Type: typ, PartNo: pn, Product: prod, ProdDate: prodDate, Boxes: boxes, OrderNo: order, Pallets: pallets, Note: note}
	}
	records := []Record{
		// 入库 13 行
		mk(1, "2026-08-31", "入库", p40, "2026-05-29", 25, "", 0, ""),
		mk(2, "2026-08-31", "入库", p30, "2026-04-29", 100, "", 0, ""),
		mk(3, "2026-08-31", "入库", p20steel, "2026-03-28", 10, "", 0, ""),
		mk(4, "2026-08-31", "入库", p0w200, "2026-07-04", 10, "", 0, ""),
		mk(5, "2026-08-31", "入库", p0w4, "2026-04-19", 400, "", 0, ""),
		mk(6, "2026-09-12", "入库", p20, "2026-05-09", 250, "", 0, ""),
		mk(7, "2026-09-12", "入库", p40, "2026-07-12", 50, "", 0, ""),
		mk(8, "2026-09-12", "入库", p30, "2026-06-02", 350, "", 0, ""),
		mk(9, "2026-09-12", "入库", p10w, "2026-09-01", 250, "", 0, ""),
		mk(10, "2026-09-12", "入库", p0w4, "2026-08-05", 482, "", 0, ""),
		mk(11, "2026-09-18", "入库", p0w4, "2026-08-05", 418, "", 0, ""),
		mk(12, "2026-09-21", "入库", p0w4, "2026-08-05", 100, "", 0, ""),
		mk(13, "2026-09-28", "入库", p0w4, "2026-09-05", 50, "", 0, ""),
		// 出库 9 行（原表有单号/日期的）
		mk(14, "2026-09-14", "出库", p0w4, "2026-04-19", 20, "XS26000326", 0, ""),
		mk(15, "2026-09-14", "出库", p20, "2026-05-09", 20, "XS26000326", 1, ""),
		mk(16, "2026-09-14", "出库", p10w, "2026-09-01", 80, "XS26000326", 2, ""),
		mk(17, "2026-09-15", "出库", p10w, "2026-09-01", 40, "XS26000329", 1, ""),
		mk(18, "2026-09-17", "出库", p10w, "2026-09-01", 40, "XS26000331", 1, ""),
		mk(19, "2026-09-18", "出库", p20, "2026-05-09", 10, "BXS26000508", 1, ""),
		mk(20, "2026-09-18", "出库", p10w, "2026-09-01", 50, "BXS26000508", 1, ""),
		mk(21, "2026-09-18", "出库", p30, "2026-04-29", 80, "", 2, "原表无单号"),
		mk(22, "2026-09-22", "出库", p10w, "2026-09-01", 30, "XS26000339", 1, ""),
		//  stray 08880-83680 50箱：原表无日期/单号，按位置记为2026-09-18，按先进先出拆成两行
		mk(23, "2026-09-18", "出库", p40, "2026-05-29", 25, "", 0, "原表无日期/单号，按位置记为9月18日；FIFO拆分之一（2026-05-29生产日期 25箱出清）"),
		mk(24, "2026-09-18", "出库", p40, "2026-07-12", 25, "", 0, "原表无日期/单号，按位置记为9月18日；FIFO拆分之二（2026-07-12生产日期 出25箱，剩25箱）"),
	}
	return Data{
		Products: products,
		Settings: Settings{Rate: 22, Multiplier: 1.5, PalletFee: 15, Holidays: []string{}},
		Records:  records,
		NextID:   25,
	}
}

var lastBackup string

// 备份文件夹：设置里填了就用填的，没填就用 exe 旁边的“备份”文件夹
func backupDir() string {
	d := strings.TrimSpace(db.Settings.BackupDir)
	if d != "" {
		return d
	}
	return filepath.Join(filepath.Dir(dataFile), "备份")
}

// 每天第一次启动备份一次：当天已经有 data-YYYY-MM-DD.json 就跳过，不重复备
// force=true 时是手动“立即备份”，当天已有的也覆盖成最新数据
func doBackup(force bool) (string, error) {
	dir := backupDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	today := time.Now().Format("2006-01-02")
	dest := filepath.Join(dir, "data-"+today+".json")
	if !force {
		if _, err := os.Stat(dest); err == nil {
			lastBackup = dest
			return dest, nil
		}
	}
	b, err := os.ReadFile(dataFile)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(dest, b, 0644); err != nil {
		return "", err
	}
	lastBackup = dest
	return dest, nil
}

// 从 path 恢复数据：文件存在、能解析、且有产品时才采用，返回是否成功。
// path 为空时直接返回 false。恢复成功后调用方再 save() 写回 data.json 和 .bak。
func restoreFrom(path, label string) bool {
	if path == "" {
		return false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var d Data
	if err := json.Unmarshal(b, &d); err != nil || len(d.Products) == 0 {
		return false
	}
	db = d
	log.Println("data.json 已损坏或丢失，已用", label, "恢复：", path)
	return true
}

// 每天备份文件夹里最新的 data-YYYY-MM-DD.json（日期越大越新）。
// 注意：data.json 丢了/坏了时，自定义备份文件夹的设置也跟着丢了，
// 所以这里只能找默认的 exe 旁边“备份”文件夹；
// 自定义文件夹里的备份仍需按使用说明手动恢复。
func latestDailyBackup() string {
	dir := filepath.Join(filepath.Dir(dataFile), "备份")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	latest := ""
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, "data-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		if name > latest {
			latest = name
		}
	}
	if latest == "" {
		return ""
	}
	return filepath.Join(dir, latest)
}

// 启动时按 data.json → 保险副本 → 每天备份 → 9 月种子的顺序恢复，
// 绝不在还有可用备份时直接回种子，更不能让种子数据盖掉保险副本。
func load() {
	exe, _ := os.Executable()
	dataFile = filepath.Join(filepath.Dir(exe), "data.json")
	b, err := os.ReadFile(dataFile)
	if err != nil {
		// data.json 不见了（误删、被杀毒软件隔离等）：先试保险副本，再试每天备份，都不行才回 9 月种子。
		// 注意：不能先 seed 再 save，那会把保险副本也盖成种子数据。
		if !restoreFrom(dataFile+".bak", "保险副本 data.json.bak") && !restoreFrom(latestDailyBackup(), "每天备份") {
			log.Println("data.json 不见了，且没有可用的保险副本和每天备份，回到 9 月原始数据")
			db = seed()
		}
		_ = save()
		if dest, berr := doBackup(false); berr == nil {
			log.Println("今日备份文件：", dest)
		} else {
			log.Println("备份失败（不影响使用）：", berr)
		}
		return
	}
	if err := json.Unmarshal(b, &db); err != nil {
		// data.json 坏了：先试保险副本，再试每天备份，都不行才回 9 月种子
		if !restoreFrom(dataFile+".bak", "保险副本 data.json.bak") && !restoreFrom(latestDailyBackup(), "每天备份") {
			log.Println("data.json、保险副本和每天备份都坏了或找不到了，回到 9 月原始数据")
			db = seed()
		}
		_ = save()
		if dest, berr := doBackup(false); berr == nil {
			log.Println("今日备份文件：", dest)
		} else {
			log.Println("备份失败（不影响使用）：", berr)
		}
		return
	}
	if len(db.Products) == 0 && len(db.Records) == 0 {
		db = seed()
	}
	// 迁移旧版 data.json：旧版没有零件号，按物料名称补上
	seeded := seed()
	byName := map[string]Product{}
	for _, p := range seeded.Products {
		byName[p.Name] = p
	}
	for i := range db.Products {
		if db.Products[i].PartNo == "" {
			if sp, ok := byName[db.Products[i].Name]; ok {
				db.Products[i].PartNo = sp.PartNo
			}
		}
	}
	for i := range db.Records {
		if db.Records[i].PartNo == "" {
			if sp, ok := byName[db.Records[i].Product]; ok {
				db.Records[i].PartNo = sp.PartNo
			}
		}
	}
	deriveAll()
	if dest, berr := doBackup(false); berr == nil {
		log.Println("今日备份文件：", dest)
	} else {
		log.Println("备份失败（不影响使用）：", berr)
	}
}

// ---------- 库存（按物料名称+生产日期，先进先出） ----------

func inventoryExcluding(excludeID int) []InvRow {
	m := map[string]*InvRow{}
	var keys []string
	for _, r := range db.Records {
		if excludeID != 0 && r.ID == excludeID {
			continue
		}
		pn := r.PartNo
		if pn == "" {
			pn = partNoFor(r.Product)
		}
		key := pn + "|" + r.ProdDate
		row, ok := m[key]
		if !ok {
			row = &InvRow{PartNo: pn, Product: r.Product, ProdDate: r.ProdDate, Note: db.InvNotes[key]}
			m[key] = row
			keys = append(keys, key)
		}
		p, _ := specFor(&r)
		if r.Type == "入库" {
			row.InBoxes += r.Boxes
			row.InBarrels += r.Boxes * p.BarrelsPerBox
		} else {
			row.OutBoxes += r.Boxes
			row.OutBarrels += r.Boxes * p.BarrelsPerBox
		}
	}
	sort.Strings(keys)
	// 按零件号、再按生产日期排序
	sort.Slice(keys, func(i, j int) bool {
		a, b := m[keys[i]], m[keys[j]]
		if a.PartNo != b.PartNo {
			return a.PartNo < b.PartNo
		}
		return a.ProdDate < b.ProdDate
	})
	var out []InvRow
	for _, k := range keys {
		r := m[k]
		r.BalBoxes = r.InBoxes - r.OutBoxes
		r.BalBarrels = r.InBarrels - r.OutBarrels
		switch {
		case r.BalBoxes <= 0:
			r.Status = "已出清"
		case r.OutBoxes == 0:
			r.Status = "未出库"
		default:
			r.Status = "部分出清"
		}
		out = append(out, *r)
	}
	if out == nil {
		out = []InvRow{}
	}
	return out
}

func inventory() []InvRow { return inventoryExcluding(0) }

// FIFO分配：按生产日期从早到晚扣
type Alloc struct {
	ProdDate       string `json:"prodDate"`
	Boxes          int    `json:"boxes"`
	RemainingAfter int    `json:"remainingAfter,omitempty"`
}

func fifoAlloc(product string, want int) ([]Alloc, int) {
	return fifoAllocExcluding(product, want, 0)
}

func fifoAllocExcluding(product string, want int, excludeID int) ([]Alloc, int) {
	wantPN := ""
	if p, ok := resolveProduct(product); ok {
		product = p.Name
		wantPN = p.PartNo
	}
	inv := inventoryExcluding(excludeID)
	var allocs []Alloc
	remain := want
	for _, row := range inv {
		if wantPN != "" {
			if row.PartNo != wantPN || row.BalBoxes <= 0 {
				continue
			}
		} else if row.Product != product || row.BalBoxes <= 0 {
			continue
		}
		take := row.BalBoxes
		if take > remain {
			take = remain
		}
		allocs = append(allocs, Alloc{ProdDate: row.ProdDate, Boxes: take})
		remain -= take
		if remain == 0 {
			break
		}
	}
	avail := want - remain
	if allocs == nil {
		allocs = []Alloc{}
	}
	return allocs, avail
}

func totals() (inBoxes, outBoxes, balBoxes, inBarrels, outBarrels, balBarrels int) {
	for _, r := range db.Records {
		p, _ := specFor(&r)
		b := r.Boxes * p.BarrelsPerBox
		if r.Type == "入库" {
			inBoxes += r.Boxes
			inBarrels += b
		} else {
			outBoxes += r.Boxes
			outBarrels += b
		}
	}
	return inBoxes, outBoxes, inBoxes - outBoxes, inBarrels, outBarrels, inBarrels - outBarrels
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

// ---------- HTTP ----------

func apiData(w http.ResponseWriter, r *http.Request) {
	deriveAll()
	ib, ob, bb, ibar, obar, bbar := totals()
	writeJSON(w, map[string]interface{}{
		"version":   appVersion,
		"backupDir": backupDir(), "lastBackup": lastBackup,
		"products": db.Products, "settings": db.Settings, "records": db.Records,
		"inventory": inventory(),
		"totals":    map[string]int{"inBoxes": ib, "outBoxes": ob, "balBoxes": bb, "inBarrels": ibar, "outBarrels": obar, "balBarrels": bbar},
	})
}

func apiAdd(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Date     string `json:"date"`
		Type     string `json:"type"`
		PartNo   string `json:"partNo"`
		Product  string `json:"product"`
		ProdDate string `json:"prodDate"`
		Boxes    int    `json:"boxes"`
		Time     string `json:"time"`
		IsExtra  bool   `json:"isExtra"`
		OrderNo  string `json:"orderNo"`
		Pallets  int    `json:"pallets"`
		Note     string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "数据格式不对", 400)
		return
	}
	in.Date = normalizeDateInput(in.Date)
	if in.ProdDate != "" {
		in.ProdDate = normalizeDateInput(in.ProdDate)
	}
	if in.Date == "" || !validDate(in.Date) || in.Boxes <= 0 || (in.Type != "入库" && in.Type != "出库") {
		http.Error(w, "日期格式不对：请填 2026-10-15，也可以直接输 20261015", 400)
		return
	}
	ident := in.PartNo
	if ident == "" {
		ident = in.Product
	}
	prod, ok := resolveProduct(ident)
	if !ok {
		http.Error(w, "零件号/物料名称不在产品设置里", 400)
		return
	}
	extra := calcExtra(in.Date, in.Time, in.IsExtra)
	if in.Type == "入库" {
		if in.ProdDate == "" {
			http.Error(w, "入库请填生产日期", 400)
			return
		}
		rec := Record{ID: db.NextID, Date: in.Date, Type: "入库", PartNo: prod.PartNo, Product: prod.Name, ProdDate: in.ProdDate, Boxes: in.Boxes, Time: in.Time, IsExtra: extra, OrderNo: in.OrderNo, Pallets: in.Pallets, Note: in.Note}
		db.NextID++
		derive(&rec)
		db.Records = append(db.Records, rec)
	} else {
		// 出库：留空生产日期 = 按先进先出自动拆分；填了就只从那个生产日期出
		if in.ProdDate != "" {
			avail := 0
			for _, row := range inventory() {
				if row.PartNo == prod.PartNo && row.ProdDate == in.ProdDate {
					avail = row.BalBoxes
				}
			}
			if in.Boxes > avail {
				http.Error(w, fmt.Sprintf("该生产日期只剩 %d 箱，不够出 %d 箱", avail, in.Boxes), 400)
				return
			}
			rec := Record{ID: db.NextID, Date: in.Date, Type: "出库", PartNo: prod.PartNo, Product: prod.Name, ProdDate: in.ProdDate, Boxes: in.Boxes, Time: in.Time, IsExtra: extra, OrderNo: in.OrderNo, Pallets: in.Pallets, Note: in.Note}
			db.NextID++
			derive(&rec)
			db.Records = append(db.Records, rec)
		} else {
			allocs, avail := fifoAlloc(prod.PartNo, in.Boxes)
			if avail < in.Boxes {
				http.Error(w, fmt.Sprintf("库存不够：%s（%s）一共只剩 %d 箱，要出 %d 箱，差 %d 箱", prod.Name, prod.PartNo, avail, in.Boxes, in.Boxes-avail), 400)
				return
			}
			for i, a := range allocs {
				pallets := 0
				if i == 0 {
					pallets = in.Pallets
				}
				note := in.Note
				if len(allocs) > 1 {
					note = strings.TrimSpace(in.Note + "（先进先出自动拆分）")
				}
				rec := Record{ID: db.NextID, Date: in.Date, Type: "出库", PartNo: prod.PartNo, Product: prod.Name, ProdDate: a.ProdDate, Boxes: a.Boxes, Time: in.Time, IsExtra: extra, OrderNo: in.OrderNo, Pallets: pallets, Note: note}
				db.NextID++
				derive(&rec)
				db.Records = append(db.Records, rec)
			}
		}
	}
	if err := save(); err != nil {
		http.Error(w, "保存失败："+err.Error(), 500)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func apiPreview(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Date      string `json:"date"`
		Type      string `json:"type"`
		PartNo    string `json:"partNo"`
		Product   string `json:"product"`
		ProdDate  string `json:"prodDate"`
		Boxes     int    `json:"boxes"`
		Time      string `json:"time"`
		IsExtra   bool   `json:"isExtra"`
		OrderNo   string `json:"orderNo"`
		Pallets   int    `json:"pallets"`
		Note      string `json:"note"`
		ExcludeID int    `json:"excludeId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "数据格式不对", 400)
		return
	}
	in.Date = normalizeDateInput(in.Date)
	if in.ProdDate != "" {
		in.ProdDate = normalizeDateInput(in.ProdDate)
	}
	if in.Date == "" || !validDate(in.Date) || in.Boxes <= 0 || (in.Type != "入库" && in.Type != "出库") {
		http.Error(w, "日期格式不对：请填 2026-10-15，也可以直接输 20261015", 400)
		return
	}
	ident := in.PartNo
	if ident == "" {
		ident = in.Product
	}
	prod, ok := resolveProduct(ident)
	if !ok {
		http.Error(w, "零件号/物料名称不在产品设置里", 400)
		return
	}
	extra := calcExtra(in.Date, in.Time, in.IsExtra)
	if in.Type == "入库" && in.ProdDate == "" {
		http.Error(w, "入库请填生产日期", 400)
		return
	}
	if in.ExcludeID != 0 && in.Type == "出库" && in.ProdDate == "" {
		http.Error(w, "修改出库请填生产日期：改哪一批就填哪个生产日期", 400)
		return
	}
	rec := Record{Date: in.Date, Type: in.Type, PartNo: prod.PartNo, Product: prod.Name, ProdDate: in.ProdDate, Boxes: in.Boxes, Time: in.Time, IsExtra: extra, OrderNo: in.OrderNo, Pallets: in.Pallets, Note: in.Note}
	derive(&rec)
	resp := map[string]interface{}{
		"date": in.Date, "type": in.Type, "orderNo": in.OrderNo, "partNo": prod.PartNo, "product": prod.Name,
		"prodDate": in.ProdDate, "boxes": in.Boxes, "barrels": rec.Barrels, "weight": rec.Weight,
		"fee": rec.Fee, "palletAmt": rec.PalletAmt, "isExtra": extra, "time": in.Time,
		"pallets": in.Pallets, "note": in.Note, "want": in.Boxes,
	}
	if in.Type == "出库" {
		if in.ProdDate != "" {
			avail := 0
			for _, row := range inventoryExcluding(in.ExcludeID) {
				if row.Product == prod.Name && row.ProdDate == in.ProdDate {
					avail = row.BalBoxes
				}
			}
			take := in.Boxes
			if take > avail {
				take = avail
			}
			short := 0
			if in.Boxes > avail {
				short = in.Boxes - avail
			}
			resp["allocs"] = []Alloc{{ProdDate: in.ProdDate, Boxes: take, RemainingAfter: avail - take}}
			resp["available"] = avail
			resp["short"] = short
		} else {
			allocs, avail := fifoAllocExcluding(prod.PartNo, in.Boxes, in.ExcludeID)
			balMap := map[string]int{}
			for _, row := range inventoryExcluding(in.ExcludeID) {
				if row.Product == prod.Name {
					balMap[row.ProdDate] = row.BalBoxes
				}
			}
			for i := range allocs {
				allocs[i].RemainingAfter = balMap[allocs[i].ProdDate] - allocs[i].Boxes
			}
			short := 0
			if in.Boxes > avail {
				short = in.Boxes - avail
			}
			resp["allocs"] = allocs
			resp["available"] = avail
			resp["short"] = short
		}
	} else {
		resp["allocs"] = []Alloc{}
		resp["available"] = 0
		resp["short"] = 0
	}
	writeJSON(w, resp)
}

func apiUpdate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID       int    `json:"id"`
		Date     string `json:"date"`
		Type     string `json:"type"`
		PartNo   string `json:"partNo"`
		Product  string `json:"product"`
		ProdDate string `json:"prodDate"`
		Boxes    int    `json:"boxes"`
		Time     string `json:"time"`
		IsExtra  bool   `json:"isExtra"`
		OrderNo  string `json:"orderNo"`
		Pallets  int    `json:"pallets"`
		Note     string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "数据格式不对", 400)
		return
	}
	in.Date = normalizeDateInput(in.Date)
	if in.ProdDate != "" {
		in.ProdDate = normalizeDateInput(in.ProdDate)
	}
	if in.Date == "" || !validDate(in.Date) || in.Boxes <= 0 || (in.Type != "入库" && in.Type != "出库") {
		http.Error(w, "日期格式不对：请填 2026-10-15，也可以直接输 20261015", 400)
		return
	}
	idx := -1
	for i := range db.Records {
		if db.Records[i].ID == in.ID {
			idx = i
		}
	}
	if idx < 0 {
		http.Error(w, "找不到这条记录，可能已经被删了", 404)
		return
	}
	ident := in.PartNo
	if ident == "" {
		ident = in.Product
	}
	prod, ok := resolveProduct(ident)
	if !ok {
		http.Error(w, "零件号/物料名称不在产品设置里", 400)
		return
	}
	if in.Type == "入库" && in.ProdDate == "" {
		http.Error(w, "入库请填生产日期", 400)
		return
	}
	if in.Type == "出库" {
		if in.ProdDate == "" {
			http.Error(w, "修改出库请填生产日期：改哪一批就填哪个生产日期", 400)
			return
		}
		avail := 0
		for _, row := range inventoryExcluding(in.ID) {
			if row.Product == prod.Name && row.ProdDate == in.ProdDate {
				avail = row.BalBoxes
			}
		}
		if in.Boxes > avail {
			http.Error(w, fmt.Sprintf("该生产日期只剩 %d 箱，不够出 %d 箱", avail, in.Boxes), 400)
			return
		}
	}
	extra := calcExtra(in.Date, in.Time, in.IsExtra)
	rec := &db.Records[idx]
	rec.Date = in.Date
	rec.Type = in.Type
	rec.PartNo = prod.PartNo
	rec.Product = prod.Name
	rec.ProdDate = in.ProdDate
	rec.Boxes = in.Boxes
	rec.Time = in.Time
	rec.IsExtra = extra
	rec.OrderNo = in.OrderNo
	rec.Pallets = in.Pallets
	rec.Note = in.Note
	derive(rec)
	if err := save(); err != nil {
		http.Error(w, "保存失败："+err.Error(), 500)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func apiDelete(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "数据格式不对", 400)
		return
	}
	kept := db.Records[:0]
	found := false
	for _, rec := range db.Records {
		if rec.ID == in.ID {
			found = true
			continue
		}
		kept = append(kept, rec)
	}
	if !found {
		http.Error(w, "找不到这条记录", 404)
		return
	}
	db.Records = kept
	if err := save(); err != nil {
		http.Error(w, "保存失败", 500)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func apiFifo(w http.ResponseWriter, r *http.Request) {
	product := r.URL.Query().Get("product")
	boxes, _ := strconv.Atoi(r.URL.Query().Get("boxes"))
	allocs, avail := fifoAlloc(product, boxes)
	writeJSON(w, map[string]interface{}{"allocs": allocs, "available": avail, "want": boxes, "short": boxes - avail})
}

type monthlyBP struct {
	PartNo   string  `json:"partNo"`
	Product  string  `json:"product"`
	InBoxes  int     `json:"inBoxes"`
	OutBoxes int     `json:"outBoxes"`
	InFee    float64 `json:"inFee"`
	OutFee   float64 `json:"outFee"`
	Pallets  int     `json:"pallets"`
}

type monthlyResult struct {
	From       string      `json:"from"`
	To         string      `json:"to"`
	InBoxes    int         `json:"inBoxes"`
	OutBoxes   int         `json:"outBoxes"`
	InBarrels  int         `json:"inBarrels"`
	OutBarrels int         `json:"outBarrels"`
	InFee      float64     `json:"inFee"`
	OutFee     float64     `json:"outFee"`
	PalletFee  float64     `json:"palletFee"`
	Total      float64     `json:"total"`
	ByProduct  []monthlyBP `json:"byProduct"`
}

func computeMonthly(from, to string) monthlyResult {
	var inBoxes, outBoxes, inBarrels, outBarrels int
	var inFee, outFee, palletFee float64
	bym := map[string]*monthlyBP{}
	var bpKeys []string
	for _, rec := range db.Records {
		if rec.Date < from || rec.Date > to {
			continue
		}
		pn := rec.PartNo
		if pn == "" {
			pn = partNoFor(rec.Product)
		}
		b, ok := bym[pn]
		if !ok {
			b = &monthlyBP{PartNo: pn, Product: rec.Product}
			bym[pn] = b
			bpKeys = append(bpKeys, pn)
		}
		if rec.Type == "入库" {
			inBoxes += rec.Boxes
			inBarrels += rec.Barrels
			inFee += rec.Fee
			b.InBoxes += rec.Boxes
			b.InFee += rec.Fee
		} else {
			outBoxes += rec.Boxes
			outBarrels += rec.Barrels
			outFee += rec.Fee
			palletFee += rec.PalletAmt
			b.OutBoxes += rec.Boxes
			b.OutFee += rec.Fee
			b.Pallets += rec.Pallets
		}
	}
	sort.Strings(bpKeys)
	var byProduct []monthlyBP
	for _, k := range bpKeys {
		byProduct = append(byProduct, *bym[k])
	}
	if byProduct == nil {
		byProduct = []monthlyBP{}
	}
	return monthlyResult{From: from, To: to, InBoxes: inBoxes, OutBoxes: outBoxes, InBarrels: inBarrels, OutBarrels: outBarrels, InFee: inFee, OutFee: outFee, PalletFee: palletFee, Total: inFee + outFee + palletFee, ByProduct: byProduct}
}

func resolveRange(r *http.Request) (string, string, bool) {
	if m := r.URL.Query().Get("month"); m != "" {
		nm := normalizeMonthInput(m)
		if nm == "" {
			return "", "", false
		}
		f, t := monthRange(nm)
		return f, t, true
	}
	from := normalizeDateInput(r.URL.Query().Get("from"))
	to := normalizeDateInput(r.URL.Query().Get("to"))
	if from == "" || to == "" || !validDate(from) || !validDate(to) {
		return "", "", false
	}
	return from, to, true
}

func apiMonthly(w http.ResponseWriter, r *http.Request) {
	from, to, ok := resolveRange(r)
	if !ok {
		http.Error(w, "月份/日期格式不对：月份输 202610 或 2026-10，日期输 20261015 或 2026-10-15", 400)
		return
	}
	writeJSON(w, computeMonthly(from, to))
}

// ---------- 真 Excel (.xlsx) 导出：只用标准库，手写 zip+xml ----------

// 样式号对应 styles.xml 里的 cellXfs：
// 0 普通  1 加粗  2 表头（加粗+浅蓝底） 3 标题（14号加粗蓝字）
// 4 小节标题（白字蓝底） 5 合计行（加粗+浅黄底）
type xcell struct {
	v     string
	num   bool
	style int
}

func xc(v string) xcell  { return xcell{v: v, style: 0} }
func xcb(v string) xcell { return xcell{v: v, style: 1} }
func xn(v string) xcell  { return xcell{v: v, num: true, style: 0} }
func xnb(v string) xcell { return xcell{v: v, num: true, style: 1} }
func xh(v string) xcell  { return xcell{v: v, style: 2} }
func xtitle(v string) xcell {
	return xcell{v: v, style: 3}
}
func xsec(v string) xcell  { return xcell{v: v, style: 4} }
func xtot(v string) xcell  { return xcell{v: v, style: 5} }
func xnTot(v string) xcell { return xcell{v: v, num: true, style: 5} }
func xmoney(f float64) xcell {
	return xcell{v: strconv.FormatFloat(f, 'f', 2, 64), num: true, style: 0}
}
func xmoneyb(f float64) xcell {
	return xcell{v: strconv.FormatFloat(f, 'f', 2, 64), num: true, style: 5}
}
func xmoneyTot(f float64) xcell {
	return xcell{v: strconv.FormatFloat(f, 'f', 2, 64), num: true, style: 5}
}

func escXML(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;")
	return r.Replace(s)
}

func colName(i int) string {
	// 0 -> A
	n := ""
	i++
	for i > 0 {
		i--
		n = string(rune('A'+i%26)) + n
		i /= 26
	}
	return n
}

func buildXLSX(sheetName string, rows [][]xcell, widths []float64) ([]byte, error) {
	var sheetBuf bytes.Buffer
	sheetBuf.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	sheetBuf.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><cols>`)
	for i, wd := range widths {
		fmt.Fprintf(&sheetBuf, `<col min="%d" max="%d" width="%.1f" customWidth="1"/>`, i+1, i+1, wd)
	}
	sheetBuf.WriteString(`</cols><sheetData>`)
	for ri, row := range rows {
		fmt.Fprintf(&sheetBuf, `<row r="%d">`, ri+1)
		for ci, c := range row {
			ref := colName(ci) + strconv.Itoa(ri+1)
			st := strconv.Itoa(c.style)
			if c.num {
				fmt.Fprintf(&sheetBuf, `<c r="%s" s="%s" t="n"><v>%s</v></c>`, ref, st, escXML(c.v))
			} else {
				fmt.Fprintf(&sheetBuf, `<c r="%s" s="%s" t="inlineStr"><is><t>%s</t></is></c>`, ref, st, escXML(c.v))
			}
		}
		sheetBuf.WriteString(`</row>`)
	}
	sheetBuf.WriteString(`</sheetData></worksheet>`)
	files := map[string][]byte{
		"[Content_Types].xml": []byte(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/><Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/></Types>`),
		"_rels/.rels": []byte(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`),
		"xl/workbook.xml": []byte(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="` + escXML(sheetName) + `" sheetId="1" r:id="rId1"/></sheets></workbook>`),
		"xl/_rels/workbook.xml.rels": []byte(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`),
		"xl/worksheets/sheet1.xml": sheetBuf.Bytes(),
		"xl/styles.xml": []byte(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><fonts><font><sz val="11"/><name val="Microsoft YaHei"/></font><font><b/><sz val="11"/><name val="Microsoft YaHei"/></font><font><b/><sz val="14"/><color rgb="FF1565C0"/><name val="Microsoft YaHei"/></font><font><b/><sz val="11"/><color rgb="FFFFFFFF"/><name val="Microsoft YaHei"/></font></fonts><fills><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill><fill><patternFill patternType="solid"><fgColor rgb="FFE3F2FD"/><bgColor rgb="FFE3F2FD"/></patternFill></fill><fill><patternFill patternType="solid"><fgColor rgb="FF1565C0"/><bgColor rgb="FF1565C0"/></patternFill></fill><fill><patternFill patternType="solid"><fgColor rgb="FFFFF8E1"/><bgColor rgb="FFFFF8E1"/></patternFill></fill></fills><borders><border><left/><right/><top/><bottom/><diagonal/></border><border><left style="thin"><color rgb="FFBBBBBB"/></left><right style="thin"><color rgb="FFBBBBBB"/></right><top style="thin"><color rgb="FFBBBBBB"/></top><bottom style="thin"><color rgb="FFBBBBBB"/></bottom><diagonal/></border></borders><cellStyleXfs><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs><cellXfs count="6"><xf numFmtId="0" fontId="0" fillId="0" borderId="1" xfId="0"/><xf numFmtId="0" fontId="1" fillId="0" borderId="1" xfId="0"/><xf numFmtId="0" fontId="1" fillId="2" borderId="1" xfId="0"/><xf numFmtId="0" fontId="2" fillId="0" borderId="0" xfId="0"/><xf numFmtId="0" fontId="3" fillId="3" borderId="1" xfId="0"/><xf numFmtId="0" fontId="1" fillId="4" borderId="1" xfId="0"/></cellXfs><cellStyles><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles></styleSheet>`),
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range []string{"[Content_Types].xml", "_rels/.rels", "xl/workbook.xml", "xl/_rels/workbook.xml.rels", "xl/worksheets/sheet1.xml", "xl/styles.xml"} {
		fw, err := zw.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := fw.Write(files[name]); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeXLSXFile(w http.ResponseWriter, filename, sheetName string, rows [][]xcell, widths []float64) {
	b, err := buildXLSX(sheetName, rows, widths)
	if err != nil {
		http.Error(w, "生成 Excel 失败："+err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.QueryEscape(filename))
	w.Write(b)
}

func apiMonthlyXLSX(w http.ResponseWriter, r *http.Request) {
	deriveAll()
	from, to, ok := resolveRange(r)
	if !ok {
		http.Error(w, "月份/日期格式不对：月份输 202610 或 2026-10，日期输 20261015 或 2026-10-15", 400)
		return
	}
	m := computeMonthly(from, to)
	rows := [][]xcell{
		{xtitle("月度结算")},
		{xc("结算区间：" + from + " 至 " + to)},
		{},
		{xh("项目"), xh("箱数"), xh("桶数"), xh("金额/元")},
		{xc("入库"), xn(strconv.Itoa(m.InBoxes)), xn(strconv.Itoa(m.InBarrels)), xmoney(m.InFee)},
		{xc("出库"), xn(strconv.Itoa(m.OutBoxes)), xn(strconv.Itoa(m.OutBarrels)), xmoney(m.OutFee)},
		{xc("托盘费（出库）"), xc(""), xc(""), xmoney(m.PalletFee)},
		{},
		{xsec("费用结算表")},
		{xh("序号"), xh("服务项目"), xh("结算金额/元")},
		{xn("1"), xc("装卸费（入库）"), xmoney(m.InFee)},
		{xn("2"), xc("装卸费（出库）"), xmoney(m.OutFee)},
		{xn("3"), xc("托盘金额"), xmoney(m.PalletFee)},
		{xtot("4"), xtot("合计"), xmoneyTot(m.Total)},
	}
	if len(m.ByProduct) > 0 {
		rows = append(rows, []xcell{}, []xcell{xsec("按零件号分")},
			[]xcell{xh("零件号"), xh("物料名称"), xh("入库/箱"), xh("出库/箱"), xh("入库装卸费/元"), xh("出库装卸费/元"), xh("托盘数")})
		for _, b := range m.ByProduct {
			rows = append(rows, []xcell{xc(b.PartNo), xc(b.Product), xn(strconv.Itoa(b.InBoxes)), xn(strconv.Itoa(b.OutBoxes)), xmoney(b.InFee), xmoney(b.OutFee), xn(strconv.Itoa(b.Pallets))})
		}
	}
	writeXLSXFile(w, "月度结算_"+from+"至"+to+".xlsx", "月度结算", rows, []float64{14, 42, 12, 12, 16, 16, 10})
}

func apiRecordsXLSX(w http.ResponseWriter, r *http.Request) {
	deriveAll()
	from, to, ok := resolveRange(r)
	if !ok {
		http.Error(w, "月份/日期格式不对：月份输 202610 或 2026-10，日期输 20261015 或 2026-10-15", 400)
		return
	}
	recs := []Record{}
	for _, rec := range db.Records {
		if rec.Date >= from && rec.Date <= to {
			recs = append(recs, rec)
		}
	}
	sort.Slice(recs, func(i, j int) bool {
		if recs[i].Date != recs[j].Date {
			return recs[i].Date > recs[j].Date
		}
		return recs[i].ID > recs[j].ID
	})
	rows := [][]xcell{
		{xtitle("出入库流水")},
		{xc("区间：" + from + " 至 " + to + "（倒序，最新的在上面）")},
		{},
		{xh("日期"), xh("类型"), xh("零件号"), xh("物料名称"), xh("生产日期"), xh("箱数"), xh("桶数"), xh("重量/吨"), xh("装卸费/元"), xh("单号"), xh("托盘数"), xh("备注")},
	}
	for _, rec := range recs {
		pallets := ""
		if rec.Pallets > 0 {
			pallets = strconv.Itoa(rec.Pallets)
		}
		rows = append(rows, []xcell{xc(rec.Date), xc(rec.Type), xc(rec.PartNo), xc(rec.Product), xc(rec.ProdDate), xn(strconv.Itoa(rec.Boxes)), xn(strconv.Itoa(rec.Barrels)), xn(strconv.FormatFloat(rec.Weight, 'f', 3, 64)), xmoney(rec.Fee), xc(rec.OrderNo), xc(pallets), xc(rec.Note)})
	}
	writeXLSXFile(w, "出入库流水_"+from+"至"+to+".xlsx", "出入库流水", rows, []float64{12, 8, 14, 42, 12, 8, 8, 10, 11, 14, 8, 30})
}

func apiSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Rate       float64 `json:"rate"`
		Multiplier float64 `json:"multiplier"`
		PalletFee  float64 `json:"palletFee"`
		Holidays   string  `json:"holidays"`
		BackupDir  string  `json:"backupDir"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "数据格式不对", 400)
		return
	}
	if in.Rate > 0 {
		db.Settings.Rate = in.Rate
	}
	if in.Multiplier > 0 {
		db.Settings.Multiplier = in.Multiplier
	}
	if in.PalletFee >= 0 {
		db.Settings.PalletFee = in.PalletFee
	}
	db.Settings.BackupDir = strings.TrimSpace(in.BackupDir)
	var hs []string
	for _, h := range strings.Split(in.Holidays, ",") {
		h = strings.TrimSpace(h)
		if h != "" {
			hs = append(hs, h)
		}
	}
	db.Settings.Holidays = hs
	if err := save(); err != nil {
		http.Error(w, "保存失败", 500)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func apiProducts(w http.ResponseWriter, r *http.Request) {
	var in []Product
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "数据格式不对", 400)
		return
	}
	seenPN := map[string]bool{}
	for _, p := range in {
		p.PartNo = strings.TrimSpace(p.PartNo)
		p.Name = strings.TrimSpace(p.Name)
		if p.PartNo == "" || p.Name == "" || p.BarrelsPerBox <= 0 || p.KgPerBox <= 0 {
			http.Error(w, "每个产品都要填零件号、物料名称、每箱桶数、每箱重量", 400)
			return
		}
		if seenPN[p.PartNo] {
			http.Error(w, "零件号重复了", 400)
			return
		}
		seenPN[p.PartNo] = true
	}
	// 按零件号、再按物料名称匹配旧产品，改名后流水里的名称跟着改
	for _, p := range in {
		for i := range db.Records {
			if db.Records[i].PartNo == p.PartNo || db.Records[i].Product == p.Name {
				if db.Records[i].PartNo == p.PartNo {
					db.Records[i].Product = p.Name
				}
			}
		}
	}
	db.Products = in
	if err := save(); err != nil {
		http.Error(w, "保存失败", 500)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func apiProductAdd(w http.ResponseWriter, r *http.Request) {
	var p Product
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		http.Error(w, "数据格式不对", 400)
		return
	}
	p.PartNo = strings.TrimSpace(p.PartNo)
	p.Name = strings.TrimSpace(p.Name)
	if p.PartNo == "" || p.Name == "" || p.BarrelsPerBox <= 0 || p.KgPerBox <= 0 {
		http.Error(w, "新增产品要填零件号、物料名称、每箱桶数、每箱重量（都要大于0）", 400)
		return
	}
	for _, x := range db.Products {
		if x.PartNo == p.PartNo {
			http.Error(w, "零件号 "+p.PartNo+" 已经有了，不能重复", 400)
			return
		}
	}
	db.Products = append(db.Products, p)
	if err := save(); err != nil {
		http.Error(w, "保存失败", 500)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func apiInventoryNote(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PartNo   string `json:"partNo"`
		ProdDate string `json:"prodDate"`
		Note     string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "数据格式不对", 400)
		return
	}
	in.PartNo = strings.TrimSpace(in.PartNo)
	in.ProdDate = strings.TrimSpace(in.ProdDate)
	if in.PartNo == "" || in.ProdDate == "" {
		http.Error(w, "零件号和生产日期不能为空", 400)
		return
	}
	if db.InvNotes == nil {
		db.InvNotes = map[string]string{}
	}
	key := in.PartNo + "|" + in.ProdDate
	if strings.TrimSpace(in.Note) == "" {
		delete(db.InvNotes, key)
	} else {
		db.InvNotes[key] = in.Note
	}
	if err := save(); err != nil {
		http.Error(w, "保存失败", 500)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func apiInventoryXLSX(w http.ResponseWriter, r *http.Request) {
	deriveAll()
	inv := inventory()
	ib, ob, bb, ibar, obar, bbar := totals()
	rows := [][]xcell{
		{xtitle("库存 FIFO")},
		{xc("按零件号 + 生产日期分组，先进先出按生产日期，没有批次号、没有入库日期；导出时间：" + time.Now().Format("2006-01-02 15:04"))},
		{},
		{xh("零件号"), xh("物料名称"), xh("生产日期"), xh("累计入库/箱"), xh("累计入库/桶"), xh("已出库/箱"), xh("已出库/桶"), xh("结存/箱"), xh("结存/桶"), xh("状态"), xh("备注")},
	}
	for _, row := range inv {
		rows = append(rows, []xcell{xc(row.PartNo), xc(row.Product), xc(row.ProdDate), xn(strconv.Itoa(row.InBoxes)), xn(strconv.Itoa(row.InBarrels)), xn(strconv.Itoa(row.OutBoxes)), xn(strconv.Itoa(row.OutBarrels)), xn(strconv.Itoa(row.BalBoxes)), xn(strconv.Itoa(row.BalBarrels)), xc(row.Status), xc(row.Note)})
	}
	rows = append(rows,
		[]xcell{xtot("合计"), xtot(""), xtot(""), xnTot(strconv.Itoa(ib)), xnTot(strconv.Itoa(ibar)), xnTot(strconv.Itoa(ob)), xnTot(strconv.Itoa(obar)), xnTot(strconv.Itoa(bb)), xnTot(strconv.Itoa(bbar)), xtot(""), xtot("")},
	)
	_ = ib
	_ = ob
	writeXLSXFile(w, "库存FIFO_"+time.Now().Format("20060102")+".xlsx", "库存FIFO", rows, []float64{14, 42, 12, 12, 12, 11, 11, 10, 10, 10, 30})
}

func apiExit(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"ok": true})
	go func() {
		time.Sleep(500 * time.Millisecond)
		log.Println("用户点了退出系统，正在退出")
		os.Exit(0)
	}()
}

func apiBackup(w http.ResponseWriter, r *http.Request) {
	dest, err := doBackup(true)
	if err != nil {
		http.Error(w, "备份失败："+err.Error(), 500)
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "file": dest})
}

func openBrowser(url string) {
	if runtime.GOOS == "windows" {
		// 在 Windows 上自动打开浏览器
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	}
}

func main() {
	// 没有黑窗口了，日志改写到 exe 旁边的“运行日志.txt”
	if exe, err := os.Executable(); err == nil {
		if lf, err := os.OpenFile(filepath.Join(filepath.Dir(exe), "运行日志.txt"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
			log.SetOutput(lf)
			defer lf.Close()
		}
	}
	load()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, strings.ReplaceAll(pageHTML, "__APP_VERSION__", appVersion))
	})
	mux.HandleFunc("/api/data", apiData)
	mux.HandleFunc("/api/record", apiAdd)
	mux.HandleFunc("/api/record/update", apiUpdate)
	mux.HandleFunc("/api/preview", apiPreview)
	mux.HandleFunc("/api/product/add", apiProductAdd)
	mux.HandleFunc("/api/record/delete", apiDelete)
	mux.HandleFunc("/api/fifo", apiFifo)
	mux.HandleFunc("/api/monthly", apiMonthly)
	mux.HandleFunc("/api/monthly/xlsx", apiMonthlyXLSX)
	mux.HandleFunc("/api/records/xlsx", apiRecordsXLSX)
	mux.HandleFunc("/api/inventory/xlsx", apiInventoryXLSX)
	mux.HandleFunc("/api/inventory/note", apiInventoryNote)
	mux.HandleFunc("/api/settings", apiSettings)
	mux.HandleFunc("/api/exit", apiExit)
	mux.HandleFunc("/api/backup", apiBackup)
	mux.HandleFunc("/api/products", apiProducts)
	url := "http://127.0.0.1:18766"
	ln, err := net.Listen("tcp", "127.0.0.1:18766")
	if err != nil {
		// 端口被占了：先看看是不是自己已经在跑
		client := &http.Client{Timeout: 2 * time.Second}
		if resp, gerr := client.Get(url + "/api/data"); gerr == nil {
			resp.Body.Close()
			log.Println("已经在运行了，直接打开浏览器，不再另起一个")
			openBrowser(url)
			return
		}
		log.Println("启动失败，端口 18766 被占用且不是本系统：", err)
		return
	}
	log.Println("出入库管理系统", appVersion, "已启动：", url, " 数据文件：", dataFile, " 备份文件夹：", backupDir())
	openBrowser(url)
	log.Fatal(http.Serve(ln, mux))
}

const pageHTML = `<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<title>出入库管理系统</title>
<style>
body{font-family:"Microsoft YaHei",sans-serif;font-size:18px;margin:0;background:#f4f6f8;color:#222}
header{background:#1565c0;color:#fff;padding:14px 22px}
header h1{margin:0;font-size:26px} header p{margin:6px 0 0;font-size:19px;opacity:.92}
.tabs{display:flex;gap:8px;padding:12px 22px 0}
.tabs button{font-size:18px;padding:10px 22px;border:1px solid #9e9e9e;border-bottom:none;background:#bdbdbd;color:#333;cursor:pointer;border-radius:8px 8px 0 0}
.tabs button.on{background:#fff;font-weight:bold;color:#1565c0}
section{display:none;background:#fff;margin:0 22px 22px;padding:18px;border:1px solid #ccc;border-radius:0 8px 8px 8px}
section.on{display:block}
table{border-collapse:collapse;width:100%;margin-top:12px}
th,td{border:1px solid #bbb;padding:8px 10px;text-align:left;font-size:16px}
th{background:#e3f2fd}
input,select,textarea{font-size:17px;padding:8px;border:2px solid #f9a825;background:#fffde7;border-radius:6px}
label{margin-right:14px;display:inline-block;margin-bottom:8px}
button{font-size:17px;padding:9px 18px;background:#1565c0;color:#fff;border:none;border-radius:6px;cursor:pointer}
button.del{background:#c62828} button.sec{background:#616161}
.modalOverlay{position:fixed;inset:0;background:rgba(0,0,0,.55);display:none;align-items:center;justify-content:center;z-index:99}
.modalOverlay.on{display:flex}
.modalBox{background:#fff;border-radius:10px;max-width:760px;width:92%;max-height:85vh;overflow:auto;padding:20px}
.modalBox h3{margin:0 0 12px;font-size:21px}
.modalBtns{margin-top:16px;text-align:right}
.modalBtns button{margin-left:10px}
.warn{color:#c62828;font-weight:bold}
.note{background:#fff8e1;border:1px solid #f9a825;padding:12px;border-radius:8px;font-size:16px;line-height:1.6}
.small{font-size:15px;color:#555}
.out{color:#c62828;font-weight:bold} .in{color:#1565c0;font-weight:bold}
</style></head><body>
<header style="display:flex;justify-content:space-between;align-items:center;gap:16px"><div><h1>出入库管理系统 <span style="font-size:15px;opacity:.9">版本 __APP_VERSION__</span></h1><p>客户：丰田机油</p></div><button onclick="exitSystem()" style="background:#c62828;flex-shrink:0;font-size:18px;padding:12px 22px">退出系统</button></header>
<div class="tabs">
<button id="tab1" class="on" onclick="showTab(1)">出入库流水</button>
<button id="tab2" onclick="showTab(2)">库存 FIFO</button>
<button id="tab3" onclick="showTab(3)">月度查询</button>
<button id="tab4" onclick="showTab(4)">产品设置</button>
</div>

<section id="sec1" class="on">
<h2>新增记录</h2>
<div>
<label>日期 <input type="text" id="f_date" placeholder="2026-10-15，可直接输 20261015" maxlength="10" oninput="autoDate(this)" style="width:190px"></label>
<label>类型 <select id="f_type" onchange="typeChange()"><option>入库</option><option>出库</option></select></label>
<label>零件号 <span style="position:relative;display:inline-block"><input type="text" id="f_part" placeholder="输入零件号或名称关键字筛选" oninput="filterPart()" onfocus="filterPart()" onblur="hidePartDrop()" onchange="syncPart()" autocomplete="off" style="width:230px"><span id="partDrop" style="display:none;position:absolute;left:0;top:100%;z-index:50;background:#fff;border:1px solid #999;border-radius:6px;max-height:220px;overflow:auto;min-width:360px;box-shadow:0 4px 12px rgba(0,0,0,.2)"></span></span></label>
<label>物料名称 <select id="f_product" onchange="syncProduct()"></select></label>
<label>生产日期 <input type="text" id="f_prod" placeholder="2026-05-29，可直接输 20260529" maxlength="10" oninput="autoDate(this)" style="width:190px"></label>
<label>箱数 <input type="number" id="f_boxes" min="1" style="width:110px"></label>
<label>时间（可选） <input type="time" id="f_time"></label>
<label>单号 <input type="text" id="f_order" style="width:150px"></label>
<label id="lbl_pallet">托盘数 <input type="number" id="f_pallets" min="0" value="0" style="width:90px"></label>
<label><input type="checkbox" id="f_extra"> 周日/节假日/17:30后按1.5倍</label>
</div>
<div><label>备注 <input type="text" id="f_note" style="width:420px"></label>
<button id="saveBtn" onclick="previewRecord()">预览并保存</button> <span id="editHint" style="display:none;color:#c62828;font-weight:bold"></span> <button id="cancelEditBtn" class="sec" style="display:none" onclick="cancelEdit()">取消修改</button>
<span class="small">点「预览并保存」会先弹出预览，核对无误再点，防止误点；取消会回到表单，填的内容都在。</span>
<button class="sec" onclick="fifoPreview()">出库前先看 FIFO 预览</button>
<span class="small">出库时生产日期留空 = 按生产日期从早到晚自动拆分；填了生产日期 = 只从那个生产日期出。零件号可以打字筛选（输号码或名称关键字都行），点一下就选上；物料名称选了也会带出零件号。托盘数出入库都能填，托盘费只算出库。</span></div>
<div id="fifoBox" class="note" style="margin-top:10px;display:none"></div>
<h2>出入库流水</h2>
<div id="sumLine" style="font-size:18px"></div>
<div style="margin:10px 0;display:flex;gap:12px;flex-wrap:wrap;align-items:center">
<span>导出流水：</span>
<label>按月 <input type="text" id="exp_month" value="2026-09" placeholder="202610 或 2026-10" maxlength="7" oninput="autoMonth(this)" style="width:130px"></label>
<button class="sec" onclick="exportMonthXLSX()">导出该月 Excel</button>
<label>从 <input type="text" id="exp_from" value="2026-09-01" placeholder="20260901" maxlength="10" oninput="autoDate(this)" style="width:130px"></label>
<label>到 <input type="text" id="exp_to" value="2026-09-30" placeholder="20260930" maxlength="10" oninput="autoDate(this)" style="width:130px"></label>
<button class="sec" onclick="exportRangeXLSX()">导出区间 Excel</button>
<button class="sec" onclick="exportCSV()">导出全部 CSV</button>
<button onclick="toggleFilter()">筛选</button><span id="filterInfo" class="small"></span>
</div>
<div id="filterBox" style="display:none;margin:10px 0;padding:12px;border:1px solid #1565c0;border-radius:8px;background:#e3f2fd">
<div style="margin-bottom:8px"><label>条件之间 <select id="filterLogic"><option value="and">与：同时满足全部条件</option><option value="or">或：满足任一条件</option></select></label>
<button onclick="addCond()">＋ 增加条件</button>
<button onclick="applyFilter()">应用筛选</button>
<button class="sec" onclick="clearFilter()">清除筛选</button>
<span class="small">日期、生产日期输 2026-09-01（或 20260901）；类型输 入库 或 出库；其余输关键字。筛选只影响下面列表的显示，导出还是按月/区间出。</span></div>
<div id="condList"></div>
</div>
<table><thead><tr><th>日期</th><th>类型</th><th>零件号</th><th>物料名称</th><th>生产日期</th><th>箱数</th><th>桶数</th><th>重量/吨</th><th>装卸费/元</th><th>单号</th><th>托盘数</th><th>备注</th><th></th></tr></thead><tbody id="ledger"></tbody></table>
<div style="margin-top:10px;display:flex;gap:14px;flex-wrap:wrap;align-items:center"><label>每页显示 <select id="pageSize" onchange="changePageSize()"><option value="20">20</option><option value="50">50</option><option value="100">100</option></select> 条</label><span id="pageInfo2" class="small"></span><button class="sec" onclick="prevPage()">上一页</button><button class="sec" onclick="nextPage()">下一页</button></div>
</section>

<section id="sec2">
<h2>库存 FIFO</h2>
<div class="note">先进先出按<b>生产日期</b>，不是入库日期。同一零件号，生产日期早的先出。状态：结存 0 = 已出清；出过一部分 = 部分出清；没出过 = 未出库。</div>
<div style="margin-top:10px"><label>查某个产品的各生产日期库存：零件号或物料名称 <input type="text" id="f2_id" style="width:300px" placeholder="如 08880-83680 或 5W-40"></label><button onclick="lookupBatch()">查看库存</button><button class="sec" onclick="lookupBatchAll()">看全部</button><span class="small">一行就是一个生产日期的批次，按生产日期从早到晚排，先进先出先出最早的。</span></div>
<div id="fifoBox2" class="note" style="margin-top:10px;display:none"></div>
<div style="margin:10px 0"><button class="sec" onclick="exportInventoryXLSX()">导出库存 Excel</button><span class="small">按页面上的格式导出，表头浅蓝底，合计行浅黄底。</span></div>
<table><thead><tr><th>零件号</th><th>物料名称</th><th>生产日期</th><th>累计入库/箱</th><th>累计入库/桶</th><th>已出库/箱</th><th>已出库/桶</th><th>结存/箱</th><th>结存/桶</th><th>状态</th><th>备注</th></tr></thead><tbody id="inv"></tbody></table>
<div id="invTotal" style="font-size:19px;margin-top:10px"></div>
<div><span id="invNoteSaved" class="small"></span><span class="small">库存备注那格直接写，改完点别处就自动保存，跟着 data.json 一起存。</span></div>
</section>

<section id="sec3">
<h2>月度查询</h2>
<div>
<label>月份 <input type="text" id="q_month" value="2026-09" placeholder="202610 或 2026-10" maxlength="7" oninput="autoMonth(this)" style="width:150px"></label>
<button onclick="queryMonth()">查这个月</button>
<span class="small">或</span>
<label>从 <input type="text" id="q_from" value="2026-09-01" placeholder="20260901" maxlength="10" oninput="autoDate(this)" style="width:140px"></label>
<label>到 <input type="text" id="q_to" value="2026-09-30" placeholder="20260930" maxlength="10" oninput="autoDate(this)" style="width:140px"></label>
<button onclick="queryRange()">按日期查</button>
<button onclick="exportMonthlyXLSX()">导出月度结算 Excel</button>
<span class="small">月份直接输 202610 也行，会自动变成 2026-10；导出的是当前查询结果，按费用结算表格式排版。</span>
</div>
<div id="monthly"></div>
<div class="note" style="margin-top:12px">对账说明：原账单周期是 2026-08-31 至 2026-09-30，原账单合计 1646.37 元，<b>没有算</b>那笔无日期/单号的 08880-83680 50 箱出库（装卸费 29.568 元）。本系统里那笔已按 2026-09-18、先进先出拆成两行并计费，所以 2026-08-31 至 2026-09-30 按本系统算是 <b>1675.94 元</b>。上面选 2026-09 查自然月是 1335.95 元（9 月入库费 967.36 + 出库费 218.59 + 托盘 150）。</div>
</section>

<section id="sec4">
<h2>产品设置</h2>
<div class="small">零件号、物料名称、每箱桶数、每箱重量都可以改，改完点“保存产品”，流水和库存里会跟着变。没有批次号这一项。</div>
<table><thead><tr><th>零件号</th><th>物料名称</th><th>每箱桶数</th><th>每箱重量/kg</th></tr></thead><tbody id="prodList"></tbody></table>
<button onclick="saveProducts()">保存产品</button>
<h3>新增产品</h3>
<div>
<label>零件号 <input id="np_part" style="width:140px"></label>
<label>物料名称 <input id="np_name" style="width:340px"></label>
<label>每箱桶数 <input type="number" id="np_bpb" min="1" style="width:90px"></label>
<label>每箱重量 <input type="number" id="np_kg" step="0.01" min="0" style="width:110px"> kg/箱</label>
<button onclick="addProduct()">新增产品</button>
</div>
<div class="small">新增前会先弹出预览确认；新增后立即出现在产品列表和流水的零件号下拉里，并存进 data.json。零件号不能和已有的重复。</div>
<h3>费率设置</h3>
<div>
<label>装卸费 <input type="number" id="s_rate" step="0.01" style="width:110px"> 元/吨</label>
<label>加倍倍数 <input type="number" id="s_mult" step="0.1" style="width:90px"></label>
<label>托盘费 <input type="number" id="s_pallet" step="0.01" style="width:110px"> 元/块（只算出库）</label>
</div>
<div><label>节假日（逗号隔开，格式 2026-10-01）：<input type="text" id="s_hol" style="width:420px"></label></div>
<div><label>备份文件夹：<input type="text" id="s_backup" style="width:420px" placeholder="留空 = exe 旁边的“备份”文件夹"></label>
<button class="sec" onclick="backupNow()">立即备份</button>
<span id="backupMsg" class="small"></span></div>
<div class="small">每天第一次打开会自动备份一次 data.json 到这个文件夹，文件名是 data-2026-12-09.json 这样，当天已经备过就不再重复备。要换地方就填完整路径，比如 D:\备份，填完点下面的“保存费率”一起保存。</div>
<button onclick="saveSettings()">保存费率</button>
<div class="note" style="margin-top:12px">计费规则：装卸费 = 重量 × 费率；周日、节假日、17:30 以后按倍数算；周六按原表口径算工作日，不加倍。改费率后全表费用自动重算。</div>
</section>

<div style="text-align:center;color:#888;font-size:14px;padding:0 0 18px"><a href="https://github.com/mdcool1001/ERP-DIY" target="_blank" rel="noopener" style="color:#1565c0">出入库管理系统</a> __APP_VERSION__ ｜ 数据：exe 旁边的 data.json ｜ <span id="backupInfo"></span></div>
<div class="modalOverlay" id="modalOverlay"><div class="modalBox"><h3 id="modalTitle"></h3><div id="modalContent"></div><div class="modalBtns"><button class="sec" onclick="closeModal()">取消</button><button id="modalConfirmBtn" onclick="modalConfirm()">确认</button></div></div></div>
<script>
var DATA=null;
var pageSize=20, curPage=1, sortedRows=[];
var editingId=0;
var lastMonthly={from:'2026-09-01',to:'2026-09-30'};
function autoMonth(el){var d=el.value.replace(/\D/g,'').slice(0,6); if(d.length>4) el.value=d.slice(0,4)+'-'+d.slice(4); else el.value=d;}
function autoDate(el){var d=el.value.replace(/\D/g,'').slice(0,8); var o=d; if(d.length>4) o=d.slice(0,4)+'-'+d.slice(4); if(d.length>6) o=d.slice(0,4)+'-'+d.slice(4,6)+'-'+d.slice(6); el.value=o;}
function normMonth(s){s=(s||'').trim(); var d=s.replace(/\D/g,''); if(d.length===6){var m=parseInt(d.slice(4),10); if(m<1||m>12) return ''; return d.slice(0,4)+'-'+d.slice(4);} var mm=s.match(/^(\d{4})[-/.](\d{1,2})$/); if(mm){var m2=parseInt(mm[2],10); if(m2<1||m2>12) return ''; return mm[1]+'-'+String(m2).padStart(2,'0');} return '';}
function normDate(s){s=(s||'').trim(); var d=s.replace(/\D/g,''); if(d.length===8){var v=d.slice(0,4)+'-'+d.slice(4,6)+'-'+d.slice(6); var dt=new Date(v); if(isNaN(dt)||dt.getFullYear()!=parseInt(d.slice(0,4),10)) return ''; return v;} if(d.length===6){return d.slice(0,4)+'-'+d.slice(4)+'-01';} var p=s.replace(/[/.]/g,'-').split('-'); if(p.length===3){var v2=p[0]+'-'+p[1].padStart(2,'0')+'-'+p[2].padStart(2,'0'); return isNaN(new Date(v2))?'':v2;} return '';}
function showTab(n){for(var i=1;i<=4;i++){document.getElementById('sec'+i).className=(i===n?'on':'');document.getElementById('tab'+i).className=(i===n?'on':'');}}
function typeChange(){document.getElementById('lbl_pallet').style.display='';}
function partMatches(q){q=(q||'').trim().toLowerCase(); if(!q) return DATA.products.slice(); return DATA.products.filter(function(p){return p.partNo.toLowerCase().indexOf(q)>=0||p.name.toLowerCase().indexOf(q)>=0;});}
function filterPart(){
 var q=document.getElementById('f_part').value;
 var list=partMatches(q);
 var box=document.getElementById('partDrop');
 if(!list.length){box.style.display='none'; box.innerHTML=''; return;}
 box.innerHTML=list.map(function(p){return '<div data-pn="'+p.partNo+'" data-nm="'+esc(p.name)+'" onmousedown="pickPart(this)" style="padding:8px 10px;cursor:pointer;border-bottom:1px solid #eee">'+p.partNo+' ｜ '+esc(p.name)+'</div>';}).join('');
 box.style.display='block';
}
function pickPart(el){
 document.getElementById('f_part').value=el.getAttribute('data-pn');
 document.getElementById('f_product').value=el.getAttribute('data-pn');
 document.getElementById('partDrop').style.display='none';
}
function hidePartDrop(){setTimeout(function(){var b=document.getElementById('partDrop'); if(b) b.style.display='none';},200);}
function fmt(n,d){return Number(n).toFixed(d===undefined?2:d);}
function load(){fetch('/api/data').then(function(r){return r.json();}).then(function(d){DATA=d;render();});}
function render(){
 var sel=document.getElementById('f_product');var cur=sel.value;sel.innerHTML='';
 var selp=document.getElementById('f_part');var curp=selp.value;
 DATA.products.forEach(function(p){var o=document.createElement('option');o.value=p.partNo;o.textContent=p.name+'（'+p.partNo+'）';sel.appendChild(o);});
 if(cur) sel.value=cur; if(curp) selp.value=curp; syncPart();
 document.getElementById('s_rate').value=DATA.settings.rate;
 document.getElementById('s_mult').value=DATA.settings.multiplier;
 document.getElementById('s_pallet').value=DATA.settings.palletFee;
 document.getElementById('s_hol').value=DATA.settings.holidays.join(',');
 var sb=document.getElementById('s_backup'); if(sb) sb.value=DATA.settings.backupDir||'';
 var bi=document.getElementById('backupInfo'); if(bi) bi.textContent=DATA.lastBackup?('今日已备份：'+DATA.lastBackup):('备份文件夹：'+(DATA.backupDir||''));
 sortedRows=DATA.records.slice().sort(function(a,b){if(a.date!==b.date) return a.date>b.date?-1:1; return b.id-a.id;});
 curPage=1; viewRows=null; var fi0=document.getElementById('filterInfo'); if(fi0) fi0.textContent='';
 renderLedger();
 var t=DATA.totals;
 document.getElementById('sumLine').innerHTML='累计：入库 '+t.inBoxes+' 箱 / '+t.inBarrels+' 桶 ｜ 出库 '+t.outBoxes+' 箱 / '+t.outBarrels+' 桶 ｜ 结存 '+t.balBoxes+' 箱 / '+t.balBarrels+' 桶';
 var ih='';
 DATA.inventory.forEach(function(r){
  ih+='<tr><td>'+r.partNo+'</td><td>'+r.product+'</td><td>'+r.prodDate+'</td><td>'+r.inBoxes+'</td><td>'+r.inBarrels+'</td><td>'+r.outBoxes+'</td><td>'+r.outBarrels+'</td><td><b>'+r.balBoxes+'</b></td><td><b>'+r.balBarrels+'</b></td><td>'+r.status+'</td><td><input type="text" value="'+esc(r.note||'')+'" data-pn="'+esc(r.partNo)+'" data-pd="'+esc(r.prodDate)+'" onchange="saveInvNote(this)" style="width:160px" placeholder="写点备注"></td></tr>';
 });
 document.getElementById('inv').innerHTML=ih;
 document.getElementById('invTotal').innerHTML='结存合计：<b>'+t.balBoxes+' 箱 / '+t.balBarrels+' 桶</b>';
 var ph='';
 DATA.products.forEach(function(p,i){ph+='<tr><td><input data-i="'+i+'" data-f="partNo" value="'+p.partNo+'" style="width:130px"></td><td><input data-i="'+i+'" data-f="name" value="'+p.name+'" style="width:340px"></td><td><input type="number" data-i="'+i+'" data-f="barrelsPerBox" value="'+p.barrelsPerBox+'" style="width:90px"></td><td><input type="number" step="0.01" data-i="'+i+'" data-f="kgPerBox" value="'+p.kgPerBox+'" style="width:110px"></td></tr>';});
 document.getElementById('prodList').innerHTML=ph;
 typeChange();
}
// ---- 确认弹窗（新增、删除、保存费率、保存产品共用） ----
var pendingConfirm=null;
function esc(s){return String(s==null?'':s).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;');}
function showModal(title,html,confirmLabel,fn){document.getElementById('modalTitle').textContent=title;document.getElementById('modalContent').innerHTML=html;var b=document.getElementById('modalConfirmBtn');b.textContent=confirmLabel;b.disabled=false;b.style.display='';pendingConfirm=fn;document.getElementById('modalOverlay').classList.add('on');}
function closeModal(){document.getElementById('modalOverlay').classList.remove('on');pendingConfirm=null;}
function modalConfirm(){if(!pendingConfirm) return;var fn=pendingConfirm;var b=document.getElementById('modalConfirmBtn');b.disabled=true;b.textContent='保存中…';fn();}
function renderLedger(){
 var rows=currentRows(); var total=rows.length; var pages=Math.max(1,Math.ceil(total/pageSize)); if(curPage>pages) curPage=pages; if(curPage<1) curPage=1;
 var start=(curPage-1)*pageSize; var pageRows=rows.slice(start,start+pageSize);
 var h='';
 pageRows.forEach(function(r){
  h+='<tr><td>'+r.date+'</td><td class="'+(r.type==='出库'?'out':'in')+'">'+r.type+'</td><td>'+(r.partNo||'')+'</td><td>'+r.product+'</td><td>'+r.prodDate+'</td><td>'+r.boxes+'</td><td>'+r.barrels+'</td><td>'+fmt(r.weight,3)+'</td><td>'+fmt(r.fee)+'</td><td>'+(r.orderNo||'')+'</td><td>'+(r.pallets?r.pallets:'')+'</td><td>'+(r.note||'')+'</td><td><button class="del" onclick="delRec('+r.id+')">删除</button> <button onclick="editRec('+r.id+')">修改</button></td></tr>';
 });
 document.getElementById('ledger').innerHTML=h;
 var info='第 '+curPage+' / '+pages+' 页，共 '+total+' 条';
 var a=document.getElementById('pageInfo'); if(a) a.textContent=info;
 var b=document.getElementById('pageInfo2'); if(b) b.textContent=info;
}
function changePageSize(){pageSize=parseInt(document.getElementById('pageSize').value,10)||20; curPage=1; renderLedger();}
function prevPage(){if(curPage>1){curPage--; renderLedger();}}
function nextPage(){var pages=Math.max(1,Math.ceil(currentRows().length/pageSize)); if(curPage<pages){curPage++; renderLedger();}}
var viewRows=null;
function currentRows(){return viewRows||sortedRows;}
function toggleFilter(){var b=document.getElementById('filterBox'); b.style.display=(b.style.display==='none'?'block':'none'); if(b.style.display==='block'&&!document.querySelectorAll('#condList .condRow').length) addCond();}
function addCond(){
 var div=document.createElement('div'); div.className='condRow'; div.style.margin='6px 0';
 div.innerHTML='<select class="f-field" onchange="fieldChanged(this)"><option value="date">日期</option><option value="type">类型</option><option value="partNo">零件号</option><option value="product">物料名称</option><option value="prodDate">生产日期</option><option value="orderNo">单号</option><option value="note">备注</option></select> '
 +'<select class="f-op"><option value="gt">大于</option><option value="lt">小于</option><option value="ge">大于等于</option><option value="le">小于等于</option><option value="eq">等于</option><option value="contains">包含</option><option value="notcontains">不包含</option></select> '
 +'<span class="f-valwrap"><input type="text" class="f-val" style="width:220px" placeholder="值"></span> '
 +'<button class="sec" onclick="this.parentNode.remove()">删除</button>';
 document.getElementById('condList').appendChild(div);
}
function fieldChanged(sel){
 var wrap=sel.parentNode.querySelector('.f-valwrap');
 if(sel.value==='type'){wrap.innerHTML='<select class="f-val"><option>入库</option><option>出库</option></select>';}
 else if(sel.value==='date'||sel.value==='prodDate'){wrap.innerHTML='<input type="text" class="f-val" style="width:220px" placeholder="如 2026-09-01 或 20260901" oninput="autoDate(this)">';}
 else{wrap.innerHTML='<input type="text" class="f-val" style="width:220px" placeholder="值">';}
}
function readConds(){
 var conds=[];
 document.querySelectorAll('#condList .condRow').forEach(function(row){
  var v=row.querySelector('.f-val').value.trim();
  if(v==='') return;
  conds.push({f:row.querySelector('.f-field').value,op:row.querySelector('.f-op').value,v:v});
 });
 return conds;
}
function matchCond(r,c){
 var val='';
 if(c.f==='date') val=r.date; else if(c.f==='type') val=r.type; else if(c.f==='partNo') val=r.partNo||''; else if(c.f==='product') val=r.product; else if(c.f==='prodDate') val=r.prodDate; else if(c.f==='orderNo') val=r.orderNo||''; else if(c.f==='note') val=r.note||'';
 var v=c.v;
 if(c.f==='date'||c.f==='prodDate'){var nv=normDate(v); if(nv) v=nv;}
 if(c.op==='eq') return val===v;
 if(c.op==='contains') return val.indexOf(v)>=0;
 if(c.op==='notcontains') return val.indexOf(v)<0;
 if(c.op==='gt') return val>v;
 if(c.op==='lt') return val<v;
 if(c.op==='ge') return val>=v;
 if(c.op==='le') return val<=v;
 return true;
}
function applyFilter(){
 var conds=readConds();
 if(!conds.length){alert('先加一个条件再筛选');return;}
 var logic=document.getElementById('filterLogic').value;
 viewRows=sortedRows.filter(function(r){
  if(logic==='and') return conds.every(function(c){return matchCond(r,c);});
  return conds.some(function(c){return matchCond(r,c);});
 });
 curPage=1; renderLedger();
 var fi=document.getElementById('filterInfo'); if(fi) fi.textContent='筛选中：'+viewRows.length+' 条（共 '+sortedRows.length+' 条），点“筛选”改条件或“清除筛选”恢复。';
}
function clearFilter(){
 viewRows=null; curPage=1; renderLedger();
 var fi=document.getElementById('filterInfo'); if(fi) fi.textContent='';
}
function exportMonthXLSX(){var m=normMonth(document.getElementById('exp_month').value); if(!m){alert('月份输 202610 或 2026-10 都行，月份要在 01-12 之间');return;} document.getElementById('exp_month').value=m; window.location='/api/records/xlsx?month='+m;}
function exportRangeXLSX(){var f=normDate(document.getElementById('exp_from').value); var t=normDate(document.getElementById('exp_to').value); if(!f||!t){alert('区间日期输 20260901 或 2026-09-01 都行');return;} document.getElementById('exp_from').value=f; document.getElementById('exp_to').value=t; window.location='/api/records/xlsx?from='+f+'&to='+t;}
function exportMonthlyXLSX(){window.location='/api/monthly/xlsx?from='+lastMonthly.from+'&to='+lastMonthly.to;}
function exitSystem(){
showModal('退出系统','<p>退出后这个页面就打不开了，黑色命令行窗口也会关掉。</p><p>要更新版本就这样：先点右上角“退出系统”，等黑窗口关了，再替换 exe 文件，再双击新 exe。</p><p class="small">退出不会删数据，数据在 exe 旁边的 data.json 里。</p>','确认退出',function(){
fetch('/api/exit',{method:'POST'}).then(function(){showExited();}).catch(function(){showExited();});
});
}
function showExited(){document.body.innerHTML='<div style="max-width:640px;margin:80px auto;background:#fff;border:1px solid #ccc;border-radius:10px;padding:28px;text-align:center"><h2>已退出系统</h2><p>可以关掉这个页面了。要更新版本：替换 exe 文件，再双击新 exe 打开。</p><p style="color:#555">数据在 exe 旁边的 data.json 里，退出不会删数据。</p></div>';}
function backupNow(){
var m=document.getElementById('backupMsg'); if(m) m.textContent='备份中…';
fetch('/api/backup',{method:'POST'}).then(function(r){if(!r.ok){return r.text().then(function(t){throw new Error(t);});} return r.json();}).then(function(d){if(m) m.textContent='已备份到：'+d.file; load();}).catch(function(e){if(m) m.textContent='备份失败：'+(e.message||e); alert(e.message||e);});
}
function collectRecordBody(){var pn=document.getElementById('f_part').value;var nm='';DATA.products.forEach(function(x){if(x.partNo===pn) nm=x.name;});return {date:normDate(document.getElementById('f_date').value),type:document.getElementById('f_type').value,partNo:pn,product:nm,prodDate:normDate(document.getElementById('f_prod').value),boxes:parseInt(document.getElementById('f_boxes').value||'0'),time:document.getElementById('f_time').value,isExtra:document.getElementById('f_extra').checked,orderNo:document.getElementById('f_order').value,pallets:parseInt(document.getElementById('f_pallets').value||'0'),note:document.getElementById('f_note').value,excludeId:editingId};}
function previewRecord(){
var body=collectRecordBody();
fetch('/api/preview',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)}).then(function(r){if(!r.ok){return r.text().then(function(t){throw new Error(t);});} return r.json();}).then(function(p){
var rows=[['日期',esc(p.date)],['类型',esc(p.type)],['单号',esc(p.orderNo||'（无）')],['零件号',esc(p.partNo)],['物料名称',esc(p.product)],['生产日期',esc(p.prodDate||'（留空，按先进先出自动拆分）')],['箱数',p.boxes+' 箱'],['桶数（自动）',p.barrels+' 桶'],['重量（自动）',fmt(p.weight,3)+' 吨'],['是否加倍',p.isExtra?'是（1.5倍）':'否'],['装卸费（自动）',fmt(p.fee)+' 元'],['托盘数',(p.pallets>0?p.pallets+' 块':'—')],['托盘费',p.type==='出库'?fmt(p.palletAmt)+' 元':'—'],['时间',esc(p.time||'（未填）')],['备注',esc(p.note||'（无）')]];
var h='';
if(editingId){
 var old=null; DATA.records.forEach(function(x){if(x.id===editingId) old=x;});
 if(old){
  var diffs=[];
  var cmp=[['日期',old.date,p.date],['类型',old.type,p.type],['单号',old.orderNo||'',p.orderNo||''],['零件号',old.partNo,p.partNo],['物料名称',old.product,p.product],['生产日期',old.prodDate,p.prodDate],['箱数',String(old.boxes),String(p.boxes)],['托盘数',String(old.pallets||0),String(p.pallets||0)],['时间',old.time||'',p.time||''],['备注',old.note||'',p.note||'']];
  cmp.forEach(function(c){if(c[1]!==c[2]) diffs.push(c);});
  if(old.isExtra!==p.isExtra) diffs.push(['是否加倍',old.isExtra?'是（1.5倍）':'否',p.isExtra?'是（1.5倍）':'否']);
  if(diffs.length){h+='<p>改动对照（原来 → 改成）：</p><table><tr><th>项目</th><th>原来</th><th>改成</th></tr>'+diffs.map(function(d){return '<tr><td>'+esc(d[0])+'</td><td>'+esc(d[1]||'（无）')+'</td><td>'+esc(d[2]||'（无）')+'</td></tr>';}).join('')+'</table>';}
  else{h+='<p>这次什么都没改。</p>';}
 }
}
h+='<table>'+rows.map(function(rw){return '<tr><th>'+rw[0]+'</th><td>'+rw[1]+'</td></tr>';}).join('')+'</table>';
if(p.type==='出库'){
if(p.short>0){h+='<p class="warn">库存不够：'+esc(p.product)+'（'+esc(p.partNo)+'）一共只剩 '+p.available+' 箱，要出 '+p.want+' 箱，差 '+p.short+' 箱，不能记录。请改少箱数或先入库。</p>';}
else{h+='<p>先进先出拆分（按生产日期从早到晚）：</p><table><tr><th>生产日期</th><th>出多少箱</th><th>出完后该生产日期还剩</th></tr>'+p.allocs.map(function(a){return '<tr><td>'+a.prodDate+'</td><td>'+a.boxes+' 箱</td><td>'+(a.remainingAfter||0)+' 箱</td></tr>';}).join('')+'</table>';}
}else{h+='<p>入库：不扣库存，记到生产日期 '+esc(p.prodDate)+' 这一组。</p>';}
h+='<p class="small">请核对一遍，确认无误再点；点取消会回到表单，刚才填的内容都在。</p>';
if(editingId){showModal('修改记录 — 请先确认',h,'确认修改',function(){confirmEdit(body);});}else{showModal('新增记录 — 请先确认',h,'确认记录',function(){confirmAdd(body);});}
if(p.short>0){document.getElementById('modalConfirmBtn').disabled=true;}
}).catch(function(e){alert(e.message||e);});
}
function confirmAdd(body){
fetch('/api/record',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)}).then(function(r){if(!r.ok){return r.text().then(function(t){throw new Error(t);});} closeModal(); load(); document.getElementById('f_boxes').value='';document.getElementById('f_note').value='';document.getElementById('f_order').value='';document.getElementById('f_pallets').value='0';}).catch(function(e){var b=document.getElementById('modalConfirmBtn');b.disabled=false;b.textContent='确认记录';alert(e.message||e);});
}
function confirmEdit(body){
var payload=Object.assign({},body,{id:editingId});
fetch('/api/record/update',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(payload)}).then(function(r){if(!r.ok){return r.text().then(function(t){throw new Error(t);});} closeModal(); load(); resetEditForm();}).catch(function(e){var b=document.getElementById('modalConfirmBtn');b.disabled=false;b.textContent='确认修改';alert(e.message||e);});
}
function editRec(id){
var r=null;DATA.records.forEach(function(x){if(x.id===id) r=x;});
if(!r){alert('找不到这条记录');return;}
editingId=id;
document.getElementById('f_date').value=r.date;
document.getElementById('f_type').value=r.type;
document.getElementById('f_part').value=r.partNo;
document.getElementById('f_product').value=r.partNo;
document.getElementById('f_prod').value=r.prodDate;
document.getElementById('f_boxes').value=r.boxes;
document.getElementById('f_time').value=r.time||'';
document.getElementById('f_order').value=r.orderNo||'';
document.getElementById('f_pallets').value=r.pallets||0;
document.getElementById('f_extra').checked=!!r.isExtra;
document.getElementById('f_note').value=r.note||'';
syncPart(); typeChange();
document.getElementById('saveBtn').textContent='预览修改';
var hint=document.getElementById('editHint'); hint.style.display=''; hint.textContent='正在修改 '+r.date+' '+r.type+' '+r.boxes+' 箱那条记录，改完点“预览修改”，先预览确认再保存。';
document.getElementById('cancelEditBtn').style.display='';
showTab(1); window.scrollTo(0,0);
}
function cancelEdit(){resetEditForm();}
function resetEditForm(){
editingId=0;
document.getElementById('saveBtn').textContent='预览并保存';
document.getElementById('editHint').style.display='none';
document.getElementById('cancelEditBtn').style.display='none';
document.getElementById('f_boxes').value='';document.getElementById('f_note').value='';document.getElementById('f_order').value='';document.getElementById('f_pallets').value='0';
}
function delRec(id){
var r=null;DATA.records.forEach(function(x){if(x.id===id) r=x;});
if(!r){alert('找不到这条记录');return;}
var rows=[['日期',esc(r.date)],['类型',esc(r.type)],['单号',esc(r.orderNo||'（无）')],['零件号',esc(r.partNo)],['物料名称',esc(r.product)],['生产日期',esc(r.prodDate)],['箱数',r.boxes+' 箱'],['桶数',r.barrels+' 桶'],['重量',fmt(r.weight,3)+' 吨'],['装卸费',fmt(r.fee)+' 元'],['托盘数',(r.pallets>0?r.pallets+' 块':'—')],['备注',esc(r.note||'（无）')]];
var h='<table>'+rows.map(function(rw){return '<tr><th>'+rw[0]+'</th><td>'+rw[1]+'</td></tr>';}).join('')+'</table><p class="warn">删除后库存和先进先出会重新计算，这条记录就找不回来了。确定要删吗？</p>';
showModal('删除记录 — 请先确认',h,'确认删除',function(){
fetch('/api/record/delete',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({id:id})}).then(function(r){if(!r.ok){return r.text().then(function(t){throw new Error(t);});} closeModal(); if(id===editingId) resetEditForm(); load();}).catch(function(e){var b=document.getElementById('modalConfirmBtn');b.disabled=false;b.textContent='确认删除';alert(e.message||e);});
});
}
function syncPart(){var pn=document.getElementById('f_part').value;var p=null;DATA.products.forEach(function(x){if(x.partNo===pn) p=x;});if(p) document.getElementById('f_product').value=p.partNo;}
function syncProduct(){var pn=document.getElementById('f_product').value;var p=null;DATA.products.forEach(function(x){if(x.partNo===pn) p=x;});if(p) document.getElementById('f_part').value=p.partNo;}
function renderBatchRows(list, title){
 var box=document.getElementById('fifoBox2'); box.style.display='block';
 if(!list.length){box.innerHTML='没找到：'+esc(title)+'，请检查零件号或物料名称是不是写对了。'; return;}
 var totB=0, totBar=0;
 list.forEach(function(r){totB+=r.balBoxes; totBar+=r.balBarrels;});
 var h='<b>'+esc(title)+'</b>：共 '+list.length+' 个生产日期批次，结存合计 '+totB+' 箱 / '+totBar+' 桶<table><tr><th>零件号</th><th>物料名称</th><th>生产日期</th><th>累计入库/箱</th><th>已出库/箱</th><th>结存/箱</th><th>结存/桶</th><th>状态</th><th>备注</th></tr>';
 list.forEach(function(r){h+='<tr><td>'+r.partNo+'</td><td>'+r.product+'</td><td>'+r.prodDate+'</td><td>'+r.inBoxes+'</td><td>'+r.outBoxes+'</td><td><b>'+r.balBoxes+'</b></td><td><b>'+r.balBarrels+'</b></td><td>'+r.status+'</td><td>'+esc(r.note||'')+'</td></tr>';});
 h+='</table>';
 box.innerHTML=h;
}
function lookupBatch(){
 var q=document.getElementById('f2_id').value.trim();
 if(!q){alert('先填零件号或物料名称'); return;}
 var list=DATA.inventory.filter(function(r){return r.partNo===q||r.product===q||r.partNo.indexOf(q)>=0||r.product.indexOf(q)>=0;});
 renderBatchRows(list, q);
}
function lookupBatchAll(){renderBatchRows(DATA.inventory.slice(), '全部产品');}
function saveInvNote(el){
 var body={partNo:el.getAttribute('data-pn'),prodDate:el.getAttribute('data-pd'),note:el.value};
 fetch('/api/inventory/note',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)}).then(function(r){if(!r.ok){return r.text().then(function(t){throw new Error(t);});}
  var row=null; DATA.inventory.forEach(function(x){if(x.partNo===body.partNo&&x.prodDate===body.prodDate) row=x;}); if(row) row.note=body.note;
  var s=document.getElementById('invNoteSaved'); if(s) s.textContent='备注已保存 '+new Date().toLocaleTimeString();
 }).catch(function(e){alert(e.message||e);});
}
function exportInventoryXLSX(){window.location='/api/inventory/xlsx';}
function collectProducts(){
var rows=document.querySelectorAll('#prodList input');var prods=DATA.products.map(function(p){return {partNo:p.partNo,name:p.name,barrelsPerBox:p.barrelsPerBox,kgPerBox:p.kgPerBox};});
rows.forEach(function(inp){var i=parseInt(inp.getAttribute('data-i'));var f=inp.getAttribute('data-f');var v=inp.value;if(f==='barrelsPerBox') v=parseInt(v||'0');else if(f==='kgPerBox') v=parseFloat(v||'0');prods[i][f]=v;});
return prods;
}
function saveProducts(){
var prods=collectProducts();
for(var i=0;i<prods.length;i++){var p=prods[i];if(!p.partNo||!p.name||!(p.barrelsPerBox>0)||!(p.kgPerBox>0)){alert('第 '+(i+1)+' 个产品没填全：零件号、物料名称、每箱桶数、每箱重量都要填，且桶数/重量要大于0。');return;}}
var diffs=[];
prods.forEach(function(nw,i){var old=DATA.products[i];if(!old) return;['partNo','name','barrelsPerBox','kgPerBox'].forEach(function(f){if(String(nw[f])!==String(old[f])){diffs.push([old.partNo+' '+old.name,f,old[f],nw[f]]);}});});
if(!diffs.length){alert('产品没有改动，不用保存。');return;}
var h='<table><tr><th>产品</th><th>改的项</th><th>原来</th><th>改成</th></tr>'+diffs.map(function(d){return '<tr><td>'+esc(d[0])+'</td><td>'+esc(d[1])+'</td><td>'+esc(d[2])+'</td><td>'+esc(d[3])+'</td></tr>';}).join('')+'</table><p class="small">保存后流水和库存里会跟着变。</p>';
showModal('保存产品 — 请先确认',h,'确认保存',function(){
fetch('/api/products',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(prods)}).then(function(r){if(!r.ok){return r.text().then(function(t){throw new Error(t);});} closeModal(); load();}).catch(function(e){var b=document.getElementById('modalConfirmBtn');b.disabled=false;b.textContent='确认保存';alert(e.message||e);});
});
}
function addProduct(){
var p={partNo:document.getElementById('np_part').value.trim(),name:document.getElementById('np_name').value.trim(),barrelsPerBox:parseInt(document.getElementById('np_bpb').value||'0'),kgPerBox:parseFloat(document.getElementById('np_kg').value||'0')};
if(!p.partNo||!p.name||!(p.barrelsPerBox>0)||!(p.kgPerBox>0)){alert('新增产品要填零件号、物料名称、每箱桶数、每箱重量（都要大于0）。');return;}
var dup=null;DATA.products.forEach(function(x){if(x.partNo===p.partNo) dup='零件号 '+p.partNo+' 已经有了';});
if(dup){alert(dup+'，不能重复。');return;}
var h='<table><tr><th>零件号</th><td>'+esc(p.partNo)+'</td></tr><tr><th>物料名称</th><td>'+esc(p.name)+'</td></tr><tr><th>每箱桶数</th><td>'+p.barrelsPerBox+' 桶/箱</td></tr><tr><th>每箱重量</th><td>'+p.kgPerBox+' kg/箱</td></tr></table><p class="small">新增后立即出现在产品列表和流水的零件号下拉里，并存进 data.json。</p>';
showModal('新增产品 — 请先确认',h,'确认新增',function(){
fetch('/api/product/add',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(p)}).then(function(r){if(!r.ok){return r.text().then(function(t){throw new Error(t);});} closeModal(); load(); document.getElementById('np_part').value='';document.getElementById('np_name').value='';document.getElementById('np_bpb').value='';document.getElementById('np_kg').value='';}).catch(function(e){var b=document.getElementById('modalConfirmBtn');b.disabled=false;b.textContent='确认新增';alert(e.message||e);});
});
}
function fifoPreview(){
 var pn=document.getElementById('f_product').value;var p=pn;DATA.products.forEach(function(x){if(x.partNo===pn) p=x.name;});var b=parseInt(document.getElementById('f_boxes').value||'0');
 if(!b){alert('先填箱数');return;}
 fetch('/api/fifo?product='+encodeURIComponent(pn)+'&boxes='+b).then(function(r){return r.json();}).then(function(d){
  var box=document.getElementById('fifoBox');box.style.display='block';
  if(d.short>0){box.innerHTML='库存不够：'+p+' 一共只剩 '+d.available+' 箱，要出 '+d.want+' 箱，差 '+d.short+' 箱。';return;}
  var s='先进先出预览：'+p+' 出 '+d.want+' 箱，将这样扣：<br>';
  d.allocs.forEach(function(a){s+='生产日期 '+a.prodDate+'：出 '+a.boxes+' 箱<br>';});
  box.innerHTML=s;
 });
}
function queryMonth(){var m=normMonth(document.getElementById('q_month').value); if(!m){alert('月份输 202610 或 2026-10 都行，月份要在 01-12 之间');return;} document.getElementById('q_month').value=m; fetch('/api/monthly?month='+m).then(function(r){return r.json();}).then(showMonthly);}
function queryRange(){var f=normDate(document.getElementById('q_from').value);var t=normDate(document.getElementById('q_to').value); if(!f||!t){alert('日期输 20260901 或 2026-09-01 都行');return;} document.getElementById('q_from').value=f; document.getElementById('q_to').value=t; fetch('/api/monthly?from='+f+'&to='+t).then(function(r){return r.json();}).then(showMonthly);}
function showMonthly(d){
 lastMonthly={from:d.from,to:d.to};
 document.getElementById('monthly').innerHTML='<h3>'+d.from+' 至 '+d.to+'</h3><table><tr><th>项目</th><th>箱数</th><th>桶数</th><th>金额/元</th></tr>'
 +'<tr><td>入库</td><td>'+d.inBoxes+'</td><td>'+d.inBarrels+'</td><td>'+fmt(d.inFee)+'</td></tr>'
 +'<tr><td>出库</td><td>'+d.outBoxes+'</td><td>'+d.outBarrels+'</td><td>'+fmt(d.outFee)+'</td></tr>'
 +'<tr><td>托盘费（出库）</td><td></td><td></td><td>'+fmt(d.palletFee)+'</td></tr></table>'
 +'<h3>费用结算表</h3><table><tr><th>序号</th><th>服务项目</th><th>结算金额/元</th></tr>'
 +'<tr><td>1</td><td>装卸费（入库）</td><td>'+fmt(d.inFee)+'</td></tr>'
 +'<tr><td>2</td><td>装卸费（出库）</td><td>'+fmt(d.outFee)+'</td></tr>'
 +'<tr><td>3</td><td>托盘金额</td><td>'+fmt(d.palletFee)+'</td></tr>'
 +'<tr><td>4</td><td>合计</td><td><b>'+fmt(d.total)+'</b></td></tr></table>';
 if(d.byProduct&&d.byProduct.length){
  var bp='<h3>按零件号分</h3><table><tr><th>零件号</th><th>物料名称</th><th>入库/箱</th><th>出库/箱</th><th>入库装卸费/元</th><th>出库装卸费/元</th><th>托盘数</th></tr>';
  d.byProduct.forEach(function(b){bp+='<tr><td>'+b.partNo+'</td><td>'+b.product+'</td><td>'+b.inBoxes+'</td><td>'+b.outBoxes+'</td><td>'+fmt(b.inFee)+'</td><td>'+fmt(b.outFee)+'</td><td>'+b.pallets+'</td></tr>';});
  bp+='</table>';
  document.getElementById('monthly').innerHTML+=bp;
 }
}
function saveSettings(){
var hol=document.getElementById('s_hol').value.split(',').map(function(x){return x.trim();}).filter(function(x){return x;}).join(',');
var body={rate:parseFloat(document.getElementById('s_rate').value),multiplier:parseFloat(document.getElementById('s_mult').value),palletFee:parseFloat(document.getElementById('s_pallet').value),holidays:hol,backupDir:document.getElementById('s_backup').value.trim()};
var old=DATA.settings;
var changes=[];
if(body.rate!==old.rate) changes.push(['装卸费',old.rate+' 元/吨',body.rate+' 元/吨']);
if(body.multiplier!==old.multiplier) changes.push(['加倍倍数',old.multiplier+' 倍',body.multiplier+' 倍']);
if(body.palletFee!==old.palletFee) changes.push(['托盘费',old.palletFee+' 元/块',body.palletFee+' 元/块']);
if(hol!==(old.holidays||[]).join(',')) changes.push(['节假日清单',(old.holidays||[]).join(',')||'（无）',hol||'（无）']);
if(body.backupDir!==(old.backupDir||'')) changes.push(['备份文件夹',(old.backupDir||'（默认：exe 旁边的“备份”文件夹）'),body.backupDir||'（默认：exe 旁边的“备份”文件夹）']);
if(!changes.length){alert('费率没有改动，不用保存。');return;}
var h='<table><tr><th>项目</th><th>原来</th><th>改成</th></tr>'+changes.map(function(c){return '<tr><td>'+esc(c[0])+'</td><td>'+esc(c[1])+'</td><td>'+esc(c[2])+'</td></tr>';}).join('')+'</table><p class="small">保存后全表费用会自动重算。</p>';
showModal('保存费率 — 请先确认',h,'确认保存',function(){
fetch('/api/settings',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)}).then(function(r){if(!r.ok){return r.text().then(function(t){throw new Error(t);});} closeModal(); load();}).catch(function(e){var b=document.getElementById('modalConfirmBtn');b.disabled=false;b.textContent='确认保存';alert(e.message||e);});
});
}
function exportCSV(){
 var s='日期,类型,零件号,物料名称,生产日期,箱数,桶数,重量/吨,装卸费,单号,托盘数,备注\n';
 DATA.records.slice().sort(function(a,b){if(a.date!==b.date) return a.date>b.date?-1:1; return b.id-a.id;}).forEach(function(r){s+=r.date+','+r.type+','+(r.partNo||'')+',"'+r.product+'",'+r.prodDate+','+r.boxes+','+r.barrels+','+r.weight+','+r.fee+','+(r.orderNo||'')+','+r.pallets+',"'+(r.note||'')+'"\n';});
 var a=document.createElement('a');a.href=URL.createObjectURL(new Blob(["\ufeff"+s],{type:'text/csv'}));a.download='出入库流水.csv';a.click();
}
document.getElementById('f_date').value='2026-09-30';
load();queryMonth();
</script></body></html>
`
