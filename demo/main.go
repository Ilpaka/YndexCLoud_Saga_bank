package main

import (
	"bytes"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"
)

//go:embed ui/*
var assets embed.FS
var db *sql.DB
var idPattern = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
var transport = http.Client{Timeout: 15 * time.Second}

type Order struct {
	ID     string `json:"id"`
	Amount int64  `json:"amount"`
	Mode   string `json:"mode"`
}
type Payment struct {
	Order
	Step    string    `json:"step"`
	Created time.Time `json:"created"`
	Events  []Event   `json:"events,omitempty"`
}
type Event struct {
	At      time.Time `json:"at"`
	Service string    `json:"service"`
	Kind    string    `json:"kind"`
	Message string    `json:"message"`
}

func valid(o Order) bool {
	return idPattern.MatchString(o.ID) && o.Amount > 0 && o.Amount <= 100000000 && (o.Mode == "random" || o.Mode == "success" || o.Mode == "decline")
}
func respond(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
func problem(w http.ResponseWriter, err error) {
	log.Print(err)
	http.Error(w, "Ошибка хранилища", 500)
}
func readOrder(w http.ResponseWriter, r *http.Request) (Order, bool) {
	var o Order
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&o)
	if err != nil || !valid(o) {
		http.Error(w, "Проверь сумму и сценарий", 400)
		return o, false
	}
	return o, true
}
func event(tx *sql.Tx, id, service, kind, msg string) error {
	_, e := tx.Exec("INSERT INTO events(payment_id,service,kind,message) VALUES($1,$2,$3,$4)", id, service, kind, msg)
	return e
}
func create(w http.ResponseWriter, r *http.Request) {
	o, ok := readOrder(w, r)
	if !ok {
		return
	}
	tx, e := db.Begin()
	if e != nil {
		problem(w, e)
		return
	}
	defer tx.Rollback()
	res, e := tx.Exec("INSERT INTO payments(id,amount,mode,step) VALUES($1,$2,$3,'reserve') ON CONFLICT DO NOTHING", o.ID, o.Amount, o.Mode)
	if e != nil {
		problem(w, e)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		var amount int64
		var mode string
		e = tx.QueryRow("SELECT amount,mode FROM payments WHERE id=$1", o.ID).Scan(&amount, &mode)
		if e == nil && (amount != o.Amount || mode != o.Mode) {
			http.Error(w, "Ключ платежа уже занят", 409)
			return
		}
	} else {
		e = event(tx, o.ID, "api", "accepted", "Платёж принят. Начата Saga.")
		if e == nil {
			e = event(tx, o.ID, "shop", "pending", "API → магазин. Запрошен резерв заказа.")
		}
	}
	if e == nil {
		e = tx.Commit()
	}
	if e != nil {
		problem(w, e)
		return
	}
	respond(w, 202, o)
}

const selectPay = "SELECT id,amount,mode,step,created FROM payments"

func details(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tx, e := db.BeginTx(r.Context(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if e != nil {
		problem(w, e)
		return
	}
	defer tx.Rollback()
	var p Payment
	e = tx.QueryRow(selectPay+" WHERE id=$1", id).Scan(&p.ID, &p.Amount, &p.Mode, &p.Step, &p.Created)
	if errors.Is(e, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if e != nil {
		problem(w, e)
		return
	}
	rows, e := tx.Query("SELECT at,service,kind,message FROM events WHERE payment_id=$1 ORDER BY seq", id)
	if e != nil {
		problem(w, e)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var v Event
		if e = rows.Scan(&v.At, &v.Service, &v.Kind, &v.Message); e != nil {
			problem(w, e)
			return
		}
		p.Events = append(p.Events, v)
	}
	if e = rows.Err(); e != nil {
		problem(w, e)
		return
	}
	respond(w, 200, p)
}
func history(w http.ResponseWriter, r *http.Request) {
	rows, e := db.Query(selectPay + " ORDER BY created DESC LIMIT 20")
	if e != nil {
		problem(w, e)
		return
	}
	defer rows.Close()
	list := []Payment{}
	for rows.Next() {
		var p Payment
		if e = rows.Scan(&p.ID, &p.Amount, &p.Mode, &p.Step, &p.Created); e != nil {
			problem(w, e)
			return
		}
		list = append(list, p)
	}
	if e = rows.Err(); e != nil {
		problem(w, e)
		return
	}
	respond(w, 200, list)
}

// Each participant stores the first business outcome under the payment ID.
// Lost HTTP responses can be retried without a second debit or reservation.
func participant(role string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		o, ok := readOrder(w, r)
		if !ok {
			return
		}
		act := r.PathValue("action")
		var result string
		var e error
		if role == "shop" && act == "release" {
			time.Sleep(time.Second)
			e = db.QueryRow("UPDATE operations SET result='released' WHERE id=$1 AND amount=$2 RETURNING result", o.ID, o.Amount).Scan(&result)
		} else if (role == "shop" && act == "reserve") || (role == "bank" && act == "debit") {
			e = db.QueryRow("SELECT result FROM operations WHERE id=$1 AND amount=$2", o.ID, o.Amount).Scan(&result)
			if errors.Is(e, sql.ErrNoRows) {
				time.Sleep(time.Duration(2+rand.IntN(7)) * time.Second)
				result = "reserved"
				if role == "bank" {
					result = "debited"
					if o.Mode == "decline" || (o.Mode == "random" && rand.IntN(100) < 35) {
						result = "declined"
					}
				}
				e = db.QueryRow("INSERT INTO operations(id,amount,result) VALUES($1,$2,$3) ON CONFLICT(id) DO UPDATE SET id=operations.id WHERE operations.amount=excluded.amount RETURNING result", o.ID, o.Amount, result).Scan(&result)
			}
		} else {
			http.NotFound(w, r)
			return
		}
		if e != nil {
			problem(w, e)
			return
		}
		respond(w, 200, map[string]string{"result": result})
	}
}
func endpoint(env, fallback string) string {
	if addr := os.Getenv(env); addr != "" {
		return addr
	}
	return fallback
}
func call(url string, o Order) (string, error) {
	body, _ := json.Marshal(o)
	resp, e := transport.Post(url, "application/json", bytes.NewReader(body))
	if e != nil {
		return "", e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("upstream %d", resp.StatusCode)
	}
	var out struct{ Result string }
	e = json.NewDecoder(resp.Body).Decode(&out)
	return out.Result, e
}

type entry struct{ service, kind, msg string }

func advance(p Payment) error {
	var next string
	var ev []entry
	upstream := func(url string) (string, error) {
		result, e := call(url, p.Order)
		if e != nil {
			return "", fmt.Errorf("%s: %w", p.Step, e)
		}
		return result, nil
	}
	switch p.Step {
	case "reserve":
		res, e := upstream(endpoint("SHOP_URL", "http://shop-app:8101") + "/reserve")
		if e != nil {
			return e
		}
		if res != "reserved" {
			return fmt.Errorf("unexpected reserve %s", res)
		}
		next = "debit"
		ev = []entry{{"shop", "ok", "Магазин сохранил резерв заказа."}, {"bank", "pending", "Оркестратор → банк. Запрошено списание."}}
	case "debit":
		res, e := upstream(endpoint("BANK_URL", "http://bank-private:8102") + "/debit")
		if e != nil {
			return e
		}
		switch res {
		case "debited":
			next = "complete"
			ev = []entry{{"bank", "ok", "Банк подтвердил списание."}, {"api", "complete", "COMPLETE · платёж завершён."}}
		case "declined":
			next = "release"
			ev = []entry{{"bank", "declined", "DECLINED · банк отказал. Списаний нет."}, {"shop", "rollback", "Банк → оркестратор → магазин. Запрошено снятие резерва."}}
		default:
			return fmt.Errorf("unexpected debit %s", res)
		}
	case "release":
		res, e := upstream(endpoint("SHOP_URL", "http://shop-app:8101") + "/release")
		if e != nil {
			return e
		}
		if res != "released" {
			return fmt.Errorf("unexpected release %s", res)
		}
		next = "cancel"
		ev = []entry{{"shop", "rollback", "Резерв заказа снят. Магазин подтвердил компенсацию."}}
	case "cancel":
		time.Sleep(time.Second)
		next = "compensated"
		ev = []entry{{"api", "compensated", "COMPENSATED · платёж отменён, активного резерва нет."}}
	default:
		return nil
	}
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	rs, e := tx.Exec("UPDATE payments SET step=$1 WHERE id=$2 AND step=$3", next, p.ID, p.Step)
	if e != nil {
		return e
	}
	n, _ := rs.RowsAffected()
	if n == 0 {
		return nil
	}
	for _, v := range ev {
		if e = event(tx, p.ID, v.service, v.kind, v.msg); e != nil {
			return e
		}
	}
	return tx.Commit()
}
func runWorker() {
	var busy sync.Map
	for {
		rows, e := db.Query(selectPay + " WHERE step NOT IN ('complete','compensated') ORDER BY created LIMIT 32")
		if e == nil {
			for rows.Next() {
				var p Payment
				if e = rows.Scan(&p.ID, &p.Amount, &p.Mode, &p.Step, &p.Created); e != nil {
					break
				}
				if _, exists := busy.LoadOrStore(p.ID, true); exists {
					continue
				}
				go func(p Payment) {
					defer busy.Delete(p.ID)
					if err := advance(p); err != nil {
						log.Print(err)
						_, _ = db.Exec("INSERT INTO events(payment_id,service,kind,message) SELECT $1,'api','retry','Связь прервана. Повтор с исходным ключом.' WHERE NOT EXISTS (SELECT 1 FROM events WHERE payment_id=$1 AND kind='retry' AND at>now()-interval '10 seconds')", p.ID)
						time.Sleep(2 * time.Second)
					}
				}(p)
			}
			rows.Close()
		} else {
			log.Print(e)
		}
		time.Sleep(250 * time.Millisecond)
	}
}
func main() {
	var e error
	db, e = sql.Open("postgres", os.Getenv("DATABASE_URL"))
	if e != nil {
		log.Fatal(e)
	}
	db.SetMaxOpenConns(24)
	role := os.Getenv("ROLE")
	port := "8080"
	mux := http.NewServeMux()
	if role == "api" {
		_, e = db.Exec("CREATE TABLE IF NOT EXISTS payments(id text PRIMARY KEY,amount bigint NOT NULL,mode text NOT NULL,step text NOT NULL,created timestamptz NOT NULL DEFAULT now());CREATE TABLE IF NOT EXISTS events(seq bigserial PRIMARY KEY,payment_id text REFERENCES payments(id),at timestamptz NOT NULL DEFAULT clock_timestamp(),service text,kind text,message text);CREATE INDEX IF NOT EXISTS events_payment ON events(payment_id,seq)")
		mux.HandleFunc("POST /api/payments", create)
		mux.HandleFunc("GET /api/payments/{id}", details)
		mux.HandleFunc("GET /api/payments", history)
		mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimPrefix(r.URL.Path, "/")
			if path == "" {
				path = "index.html"
			}
			b, err := assets.ReadFile("ui/" + path)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			http.ServeContent(w, r, path, time.Time{}, bytes.NewReader(b))
		})
	} else {
		switch role {
		case "shop":
			port = "8101"
		case "bank":
			port = "8102"
		default:
			log.Fatal("unknown role")
		}
		_, e = db.Exec("CREATE TABLE IF NOT EXISTS operations(id text PRIMARY KEY,amount bigint NOT NULL,result text NOT NULL)")
		mux.HandleFunc("POST /{action}", participant(role))
	}
	if e != nil {
		log.Fatal(e)
	}
	if role == "api" {
		go runWorker()
	}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			http.Error(w, "database unavailable", 503)
			return
		}
		io.WriteString(w, "ok")
	})
	log.Printf("%s listening on %s", role, port)
	log.Fatal((&http.Server{Addr: endpoint("LISTEN_ADDR", ":"+port), Handler: mux, ReadHeaderTimeout: 5 * time.Second}).ListenAndServe())
}
