package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const version = "1.2.0"

var (
	port       = envOrDefault("PORT", "8081")
	uploadDir  = envOrDefault("UPLOAD_DIR", "./images")
	maxSize    = envOrDefaultInt("MAX_SIZE_MB", 50) * 1024 * 1024
	allowedExt = map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true, ".bmp": true,
		".tif": true, ".tiff": true, ".webp": true,
	}
	db         *sql.DB
	startTime  = time.Now()
	dbPath     = envOrDefault("DB_PATH", "./data/trackpack.db")
	backupDir  = envOrDefault("BACKUP_DIR", filepath.Join(filepath.Dir(dbPath), "backups"))
)

type DashboardData struct {
	Uptime      string         `json:"uptime"`
	Version     string         `json:"version"`
	TotalFotos  int            `json:"total_fotos"`
	TotalGuias  int            `json:"total_guias"`
	TotalPlanillas int         `json:"total_planillas"`
	TotalLecturas int          `json:"total_lecturas"`
	Principales int            `json:"principales"`
	Danio       int            `json:"danio"`
	ConGPS      int            `json:"con_gps"`
	PorDia      []DateCount    `json:"por_dia"`
	PorEscaner  []ScannerCount `json:"por_escaner"`
	Ultimas     []FotoRow      `json:"ultimas"`
}

type DateCount struct {
	Date  string `json:"date"`
	Count int    `json:"count"`
}

type ScannerCount struct {
	Escaner string `json:"escaner"`
	Count   int    `json:"count"`
}

type FotoRow struct {
	ID        int     `json:"id"`
	Guia      string  `json:"guia"`
	Tipo      string  `json:"tipo"`
	ScannerID string  `json:"scanner_id"`
	Path      string  `json:"path"`
	Checksum  string  `json:"checksum,omitempty"`
	Size      int64   `json:"size"`
	Lat       float64 `json:"lat,omitempty"`
	Lng       float64 `json:"lng,omitempty"`
	CreatedAt string  `json:"created_at"`
}

type UploadResponse struct {
	Status   string `json:"status"`
	Message  string `json:"message"`
	Path     string `json:"path"`
	Guia     string `json:"guia"`
	URL      string `json:"url"`
	Checksum string `json:"checksum,omitempty"`
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envOrDefaultInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func initDB() {
	var err error
	db, err = sql.Open("sqlite", dbPath)
	if err != nil {
		log.Fatalf("Error abriendo DB: %v", err)
	}
	db.SetMaxOpenConns(1)
	db.Exec("PRAGMA journal_mode=WAL")
	db.Exec("PRAGMA busy_timeout=5000")

	queries := []string{
		`CREATE TABLE IF NOT EXISTS fotos (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			guia TEXT NOT NULL,
			tipo TEXT DEFAULT 'PRINCIPAL',
			scanner_id TEXT,
			path TEXT,
			checksum TEXT,
			size INTEGER,
			lat REAL,
			lng REAL,
			created_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_fotos_guia ON fotos(guia)`,
		`CREATE TABLE IF NOT EXISTS planillas (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			consecutivo INTEGER NOT NULL,
			vehiculo TEXT,
			status TEXT DEFAULT 'abierta',
			device_id TEXT,
			created_at TEXT,
			updated_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_planillas_consecutivo ON planillas(consecutivo)`,
		`CREATE TABLE IF NOT EXISTS lecturas (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			plantilla_id INTEGER,
			codigo TEXT NOT NULL,
			uuid TEXT,
			device_id TEXT,
			estado TEXT DEFAULT 'OK',
			comentario TEXT,
			checksum TEXT,
			created_at TEXT,
			remitente TEXT,
			destinatario TEXT,
			destino TEXT,
			piezas TEXT,
			encomienda TEXT,
			FOREIGN KEY (plantilla_id) REFERENCES planillas(id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_lecturas_plantilla ON lecturas(plantilla_id)`,
		`CREATE INDEX IF NOT EXISTS idx_lecturas_codigo ON lecturas(codigo)`,
		`CREATE TABLE IF NOT EXISTS destinos (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			nombre TEXT NOT NULL UNIQUE,
			sede TEXT
		)`,
	}
	for _, q := range queries {
		if _, err := db.Exec(q); err != nil {
			log.Fatalf("Error creando tabla: %v", err)
		}
	}

	// Seed destinos
	var count int
	db.QueryRow("SELECT COUNT(*) FROM destinos").Scan(&count)
	if count == 0 {
		destinos := []string{"Tocoa", "Tegucigalpa", "San Pedro Sula", "Comayagua", "La Ceiba", "Ocotepeque"}
		for _, d := range destinos {
			db.Exec("INSERT INTO destinos (nombre) VALUES (?)", d)
		}
		log.Printf("Destinos seed: %d insertados", len(destinos))
	}

	// Migrar lecturas: agregar columnas nuevas si no existen
	for _, col := range []string{"remitente", "destinatario", "destino", "piezas", "encomienda"} {
		db.Exec(fmt.Sprintf("ALTER TABLE lecturas ADD COLUMN %s TEXT", col))
	}

	log.Printf("Base de datos SQLite lista: %s", dbPath)
}

func main() {
	if err := os.MkdirAll(uploadDir, 0755); err != nil {
		log.Fatalf("Error creating upload directory %s: %v", uploadDir, err)
	}
	os.MkdirAll(filepath.Dir(dbPath), 0755)
	os.MkdirAll(backupDir, 0755)
	initDB()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/upload", uploadHandler)
	mux.HandleFunc("/api/db/upload", dbUploadHandler)
	mux.HandleFunc("/api/destinos", destinosHandler)
	mux.HandleFunc("/api/planillas", planillaHandler)
	// planillaDetalleHandler catches /api/planillas/{id}/lecturas and /api/planillas/dia
	mux.HandleFunc("/api/planillas/", planillaDetalleHandler)
	mux.HandleFunc("/api/lecturas", lecturasHandler)
	mux.HandleFunc("/health", healthHandler)
	mux.HandleFunc("/stats", statsHandler)
	mux.HandleFunc("/api/dashboard", apiDashboardHandler)
	mux.HandleFunc("/dashboard", dashboardHandler)
	mux.Handle("/images/", http.StripPrefix("/images/", http.FileServer(http.Dir(uploadDir))))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/dashboard", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	})

	addr := ":" + port
	log.Printf("TrackPack v%s - Servicio de captura (SQLite)", version)
	log.Printf("Escuchando en %s", addr)
	log.Printf("Directorio de almacenamiento: %s", uploadDir)
	log.Printf("Base de datos: %s", dbPath)
	log.Printf("Tamano maximo por archivo: %d MB", maxSize/(1024*1024))

	srv := &http.Server{
		Addr:         addr,
		Handler:      mux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("Server error: %v", err)
	}
}

func uploadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	guia := strings.TrimSpace(r.URL.Query().Get("guia"))
	scannerID := strings.TrimSpace(r.URL.Query().Get("escaner"))
	latStr := strings.TrimSpace(r.URL.Query().Get("lat"))
	lngStr := strings.TrimSpace(r.URL.Query().Get("lng"))
	tipo := strings.TrimSpace(r.URL.Query().Get("tipo"))
	checksumParam := strings.TrimSpace(r.URL.Query().Get("checksum"))
	cede := strings.TrimSpace(r.URL.Query().Get("cede"))
	if cede == "" {
		cede = "SPS_JP2"
	}
	if tipo == "" {
		tipo = "PRINCIPAL"
	}
	if guia == "" {
		guia = strings.TrimSpace(r.URL.Query().Get("package_id"))
	}
	if guia == "" {
		writeJSON(w, http.StatusBadRequest, UploadResponse{
			Status: "error", Message: "parametro 'guia' es requerido",
		})
		return
	}
	if scannerID == "" {
		scannerID = "desconocido"
	}

	var lat, lng float64
	if latStr != "" && lngStr != "" {
		if l, err := strconv.ParseFloat(latStr, 64); err == nil {
			lat = l
		}
		if l, err := strconv.ParseFloat(lngStr, 64); err == nil {
			lng = l
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, int64(maxSize))

	contentType := r.Header.Get("Content-Type")
	var data []byte
	var filename string
	var err error

	if strings.HasPrefix(contentType, "multipart/form-data") {
		err = r.ParseMultipartForm(int64(maxSize))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, UploadResponse{
				Status: "error", Message: "Error al parsear multipart: " + err.Error(),
			})
			return
		}
		file, header, err := r.FormFile("imagen")
		if err != nil {
			file, header, err = r.FormFile("file")
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, UploadResponse{
				Status: "error", Message: "campo 'imagen' o 'file' no encontrado en el formulario",
			})
			return
		}
		defer file.Close()

		data, err = io.ReadAll(file)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, UploadResponse{
				Status: "error", Message: "Error al leer archivo",
			})
			return
		}
		filename = header.Filename
	} else {
		data, err = io.ReadAll(r.Body)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, UploadResponse{
				Status: "error", Message: "Error al leer body",
			})
			return
		}
		filename = r.URL.Query().Get("filename")
		if filename == "" {
			filename = "foto.webp"
		}
	}

	ext := strings.ToLower(filepath.Ext(filename))
	if !allowedExt[ext] {
		ext = ".jpg"
	}

	now := time.Now()
	dirGuia := filepath.Join(uploadDir, cede, now.Format("2006-01"), now.Format("02"), guia)
	if err := os.MkdirAll(dirGuia, 0755); err != nil {
		writeJSON(w, http.StatusInternalServerError, UploadResponse{
			Status: "error", Message: "Error al crear directorio",
		})
		return
	}

	filename = fmt.Sprintf("%s%s",
		strings.TrimSuffix(filename, filepath.Ext(filename)),
		ext,
	)

	destPath := filepath.Join(dirGuia, filename)
	if err := os.WriteFile(destPath, data, 0644); err != nil {
		writeJSON(w, http.StatusInternalServerError, UploadResponse{
			Status: "error", Message: "Error al guardar archivo",
		})
		return
	}

	log.Printf("[UPLOAD] guia=%s escaner=%s tipo=%s checksum=%s archivo=%s tamano=%d",
		guia, scannerID, tipo, checksumParam, destPath, len(data))

	_, err = db.Exec(
		"INSERT INTO fotos (guia, tipo, scanner_id, path, checksum, size, lat, lng, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
		guia, tipo, scannerID, destPath, checksumParam, len(data), lat, lng, now.Format(time.RFC3339),
	)
	if err != nil {
		log.Printf("Error insertando foto en DB: %v", err)
	}

	serverURL := os.Getenv("SERVER_URL")
	if serverURL == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		serverURL = fmt.Sprintf("%s://%s", scheme, r.Host)
	}
	imageURL := fmt.Sprintf("%s/images/%s/%s/%s/%s/%s", serverURL, cede, now.Format("2006-01"), now.Format("02"), guia, filename)

	writeJSON(w, http.StatusOK, UploadResponse{
		Status:   "ok",
		Message:  "Imagen recibida correctamente",
		Path:     destPath,
		Guia:     guia,
		URL:      imageURL,
		Checksum: checksumParam,
	})
}

func dbUploadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 200*1024*1024) // 200 MB max
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, "Error parsing form: "+err.Error(), http.StatusBadRequest)
		return
	}

	file, _, err := r.FormFile("db")
	if err != nil {
		http.Error(w, "Field 'db' required: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()

	deviceID := strings.TrimSpace(r.FormValue("device_id"))
	if deviceID == "" {
		deviceID = "unknown"
	}

	deviceBackupDir := filepath.Join(backupDir, deviceID)
	os.MkdirAll(deviceBackupDir, 0755)

	timestamp := time.Now().Format("2006-01-02_150405")
	destPath := filepath.Join(deviceBackupDir, fmt.Sprintf("trackpack_%s.db", timestamp))

	dst, err := os.Create(destPath)
	if err != nil {
		http.Error(w, "Error creating file: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer dst.Close()

	written, err := io.Copy(dst, file)
	if err != nil {
		http.Error(w, "Error saving file: "+err.Error(), http.StatusInternalServerError)
		return
	}

	log.Printf("DB backup recibido: %s (%d bytes)", destPath, written)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":    "ok",
		"path":      destPath,
		"size":      written,
		"device_id": deviceID,
	})
}

func destinosHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	rows, err := db.Query("SELECT id, nombre, sede FROM destinos ORDER BY nombre")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	type Destino struct {
		ID     int    `json:"id"`
		Nombre string `json:"nombre"`
		Sede   string `json:"sede,omitempty"`
	}
	var destinos []Destino
	for rows.Next() {
		var d Destino
		var sede *string
		if err := rows.Scan(&d.ID, &d.Nombre, &sede); err != nil {
			continue
		}
		if sede != nil {
			d.Sede = *sede
		}
		destinos = append(destinos, d)
	}
	json.NewEncoder(w).Encode(destinos)
}

func planillaHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "message": "JSON invalido: " + err.Error()})
		return
	}

	consecutivo := int(body["consecutivo"].(float64))
	vehiculo := toString(body["vehiculo"])
	status := toString(body["status"])
	deviceID := toString(body["device_id"])
	createdAt := toString(body["created_at"])
	updatedAt := toString(body["updated_at"])

	if status == "" {
		status = "abierta"
	}
	if createdAt == "" {
		createdAt = time.Now().Format(time.RFC3339)
	}
	if updatedAt == "" {
		updatedAt = createdAt
	}

	result, err := db.Exec(
		"INSERT INTO planillas (consecutivo, vehiculo, status, device_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
		body["consecutivo"], body["vehiculo"], body["status"], body["device_id"], body["created_at"], body["updated_at"],
	)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error", "message": err.Error()})
		return
	}

	id, _ := result.LastInsertId()
	log.Printf("[PLANILLA] id=%d consecutivo=%d vehiculo=%s device=%s", id, consecutivo, vehiculo, deviceID)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status": "ok",
		"id":     id,
	})
}

func lecturasHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "error", "message": "JSON invalido: " + err.Error()})
		return
	}

	plantillaID := int(body["plantilla_id"].(float64))
	codigo := toString(body["codigo"])
	uuid := toString(body["uuid"])
	deviceID := toString(body["device_id"])
	estado := toString(body["estado"])
	comentario := toString(body["comentario"])
	remitente := toString(body["remitente"])
	destinatario := toString(body["destinatario"])
	destino := toString(body["destino"])
	piezas := toString(body["piezas"])
	encomienda := toString(body["encomienda"])
	checksumParam := toString(body["checksum"])
	createdAt := toString(body["created_at"])

	if estado == "" {
		estado = "OK"
	}
	if createdAt == "" {
		createdAt = time.Now().Format(time.RFC3339)
	}

	result, err := db.Exec(
		"INSERT INTO lecturas (plantilla_id, codigo, uuid, device_id, estado, comentario, remitente, destinatario, destino, piezas, encomienda, checksum, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		plantillaID, codigo, uuid, deviceID, estado, comentario, remitente, destinatario, destino, piezas, encomienda, checksumParam, createdAt,
	)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "error", "message": err.Error()})
		return
	}

	id, _ := result.LastInsertId()
	log.Printf("[LECTURA] id=%d plantilla=%d codigo=%s uuid=%s device=%s", id, plantillaID, codigo, uuid, deviceID)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status": "ok",
		"id":     id,
	})
}

func toString(v interface{}) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"version": version,
		"uptime":  time.Since(startTime).String(),
	})
}

func statsHandler(w http.ResponseWriter, r *http.Request) {
	var totalFiles int
	filepath.Walk(uploadDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			totalFiles++
		}
		return nil
	})

	var fotosCount, planillasCount, lecturasCount int
	db.QueryRow("SELECT COUNT(*) FROM fotos").Scan(&fotosCount)
	db.QueryRow("SELECT COUNT(*) FROM planillas").Scan(&planillasCount)
	db.QueryRow("SELECT COUNT(*) FROM lecturas").Scan(&lecturasCount)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"uptime":       time.Since(startTime).String(),
		"version":      version,
		"total_files":  totalFiles,
		"fotos_db":     fotosCount,
		"planillas_db": planillasCount,
		"lecturas_db":  lecturasCount,
	})
}

func apiDashboardHandler(w http.ResponseWriter, r *http.Request) {
	data := buildDashboard()
	writeJSON(w, http.StatusOK, data)
}

func buildDashboard() DashboardData {
	log.Printf("[BUILD_DASHBOARD] querying fotos...")
	rows, _ := db.Query("SELECT id, guia, tipo, scanner_id, path, checksum, COALESCE(size,0), COALESCE(lat,0), COALESCE(lng,0), COALESCE(created_at,'') FROM fotos ORDER BY id DESC LIMIT 500")
	if rows != nil {
		defer rows.Close()
	}
	log.Printf("[BUILD_DASHBOARD] fotos query done")

	var entries []FotoRow
	if rows != nil {
		for rows.Next() {
			var f FotoRow
			rows.Scan(&f.ID, &f.Guia, &f.Tipo, &f.ScannerID, &f.Path, &f.Checksum, &f.Size, &f.Lat, &f.Lng, &f.CreatedAt)
			entries = append(entries, f)
		}
	}
	rows.Close()

	var totalFotos, totalPlanillas, totalLecturas, planillasHoy int
	log.Printf("[BUILD_DASHBOARD] querying counts...")
	db.QueryRow("SELECT COUNT(*) FROM fotos").Scan(&totalFotos)
	db.QueryRow("SELECT COUNT(*) FROM planillas").Scan(&totalPlanillas)
	db.QueryRow("SELECT COUNT(*) FROM lecturas").Scan(&totalLecturas)
	db.QueryRow("SELECT COUNT(*) FROM planillas WHERE date(created_at) = date('now')").Scan(&planillasHoy)
	log.Printf("[BUILD_DASHBOARD] counts done")

	guias := make(map[string]bool)
	dateMap := make(map[string]int)
	scannerMap := make(map[string]int)
	var principales, danio, conGPS int

	for _, e := range entries {
		guias[e.Guia] = true
		if strings.HasPrefix(e.Tipo, "PRINCIPAL") || e.Tipo == "" {
			principales++
		} else {
			danio++
		}
		if e.Lat != 0 || e.Lng != 0 {
			conGPS++
		}
		if e.CreatedAt != "" {
			dateMap[e.CreatedAt[:10]]++
		}
		scannerMap[e.ScannerID]++
	}

	var dates []DateCount
	for d, c := range dateMap {
		dates = append(dates, DateCount{d, c})
	}
	sort.Slice(dates, func(i, j int) bool { return dates[i].Date > dates[j].Date })
	if dates == nil {
		dates = []DateCount{}
	}

	var scanners []ScannerCount
	for s, c := range scannerMap {
		scanners = append(scanners, ScannerCount{s, c})
	}
	sort.Slice(scanners, func(i, j int) bool { return scanners[i].Count > scanners[j].Count })
	if scanners == nil {
		scanners = []ScannerCount{}
	}

	ultimas := entries
	if len(ultimas) > 50 {
		ultimas = ultimas[:50]
	}

	return DashboardData{
		Uptime:         time.Since(startTime).Round(time.Second).String(),
		Version:        version,
		TotalFotos:     totalFotos,
		TotalGuias:     len(guias),
		TotalPlanillas: totalPlanillas,
		TotalLecturas:  totalLecturas,
		Principales:    principales,
		Danio:          danio,
		ConGPS:         conGPS,
		PorDia:         dates,
		PorEscaner:     scanners,
		Ultimas:        ultimas,
	}
}

type PlanillaConLecturas struct {
	ID          int            `json:"id"`
	Consecutivo int            `json:"consecutivo"`
	Vehiculo    string         `json:"vehiculo"`
	Status      string         `json:"status"`
	DeviceID    string         `json:"device_id"`
	CreatedAt   string         `json:"created_at"`
	UpdatedAt   string         `json:"updated_at"`
	TotalGuias  int            `json:"total_guias"`
	GuiasBuenas int            `json:"guias_buenas"`
	GuiasMalas  int            `json:"guias_malas"`
	FotosCount  int            `json:"fotos_count"`
	Lecturas    []LecturaConFotos `json:"lecturas,omitempty"`
}

type LecturaConFotos struct {
	ID         int       `json:"id"`
	Codigo     string    `json:"codigo"`
	UUID       string    `json:"uuid"`
	DeviceID   string    `json:"device_id"`
	Estado     string    `json:"estado"`
	Comentario string    `json:"comentario"`
	Checksum   string    `json:"checksum"`
	CreatedAt  string    `json:"created_at"`
	Fotos      []FotoRow `json:"fotos,omitempty"`
}

func planillasDelDia() []PlanillaConLecturas {
	log.Printf("[PLANILLAS_DIA] querying planillas...")
	rows, err := db.Query(`
		SELECT p.id, p.consecutivo, COALESCE(p.vehiculo,''), COALESCE(p.status,'abierta'), 
		       COALESCE(p.device_id,''), COALESCE(p.created_at,''), COALESCE(p.updated_at,'')
		FROM planillas p
		WHERE date(p.created_at) = date('now')
		ORDER BY p.created_at DESC
	`)
	if err != nil {
		log.Printf("[PLANILLAS_DIA] Error querying planillas: %v", err)
		return nil
	}

	var result []PlanillaConLecturas
	for rows.Next() {
		var p PlanillaConLecturas
		err := rows.Scan(&p.ID, &p.Consecutivo, &p.Vehiculo, &p.Status, &p.DeviceID, &p.CreatedAt, &p.UpdatedAt)
		if err != nil {
			log.Printf("[PLANILLAS_DIA] scan error: %v", err)
			continue
		}
		result = append(result, p)
	}
	rows.Close()

	// Cargar conteos por separado (evitar deadlock con SetMaxOpenConns=1)
	for i, p := range result {
		db.QueryRow("SELECT COUNT(*) FROM lecturas WHERE plantilla_id = ?", p.ID).Scan(&result[i].TotalGuias)
		db.QueryRow("SELECT COUNT(*) FROM lecturas WHERE plantilla_id = ? AND estado = 'OK'", p.ID).Scan(&result[i].GuiasBuenas)
		db.QueryRow("SELECT COUNT(*) FROM lecturas WHERE plantilla_id = ? AND (estado != 'OK' OR (comentario IS NOT NULL AND comentario != ''))", p.ID).Scan(&result[i].GuiasMalas)
		db.QueryRow("SELECT COUNT(*) FROM fotos WHERE guia IN (SELECT codigo FROM lecturas WHERE plantilla_id = ?)", p.ID).Scan(&result[i].FotosCount)
	}

	if result == nil {
		result = []PlanillaConLecturas{}
	}
	log.Printf("[PLANILLAS_DIA] returning %d planillas", len(result))
	return result
}

func planillasDiaHandler(w http.ResponseWriter, r *http.Request) {
	log.Printf("[PLANILLAS_DIA] request received")
	planillas := planillasDelDia()
	log.Printf("[PLANILLAS_DIA] returning %d planillas", len(planillas))
	writeJSON(w, http.StatusOK, planillas)
}

func planillaDetalleHandler(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/planillas/")

	// /api/planillas/dia → planillas del día
	if path == "dia" {
		planillasDiaHandler(w, r)
		return
	}

	// /api/planillas/{id}/lecturas → detalle con lecturas
	idStr := strings.TrimSuffix(path, "/lecturas")
	idStr = strings.TrimSuffix(idStr, "/")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	var p PlanillaConLecturas
	err = db.QueryRow(
		"SELECT id, consecutivo, COALESCE(vehiculo,''), COALESCE(status,'abierta'), COALESCE(device_id,''), COALESCE(created_at,''), COALESCE(updated_at,'') FROM planillas WHERE id = ?", id,
	).Scan(&p.ID, &p.Consecutivo, &p.Vehiculo, &p.Status, &p.DeviceID, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"status": "error", "message": "planilla no encontrada"})
		return
	}

	lRows, err := db.Query(
		"SELECT id, COALESCE(codigo,''), COALESCE(uuid,''), COALESCE(device_id,''), COALESCE(estado,'OK'), COALESCE(comentario,''), COALESCE(checksum,''), COALESCE(created_at,'') FROM lecturas WHERE plantilla_id = ? ORDER BY id", id,
	)
	if err == nil {
		defer lRows.Close()
		for lRows.Next() {
			var l LecturaConFotos
			lRows.Scan(&l.ID, &l.Codigo, &l.UUID, &l.DeviceID, &l.Estado, &l.Comentario, &l.Checksum, &l.CreatedAt)

			fRows, _ := db.Query("SELECT id, guia, COALESCE(tipo,''), COALESCE(scanner_id,''), COALESCE(path,''), COALESCE(checksum,''), COALESCE(size,0), COALESCE(lat,0), COALESCE(lng,0), COALESCE(created_at,'') FROM fotos WHERE guia = ? ORDER BY id", l.Codigo)
			if fRows != nil {
				for fRows.Next() {
					var f FotoRow
					fRows.Scan(&f.ID, &f.Guia, &f.Tipo, &f.ScannerID, &f.Path, &f.Checksum, &f.Size, &f.Lat, &f.Lng, &f.CreatedAt)
					l.Fotos = append(l.Fotos, f)
				}
				fRows.Close()
			}
			if l.Fotos == nil {
				l.Fotos = []FotoRow{}
			}
			p.Lecturas = append(p.Lecturas, l)
		}
	}
	if p.Lecturas == nil {
		p.Lecturas = []LecturaConFotos{}
	}

	writeJSON(w, http.StatusOK, p)
}

func dashboardHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/dashboard" {
		http.NotFound(w, r)
		return
	}

	log.Printf("[DASHBOARD] iniciando...")
	d := buildDashboard()
	log.Printf("[DASHBOARD] dashboard built, fetching planillas...")
	planillas := planillasDelDia()
	log.Printf("[DASHBOARD] %d planillas del dia", len(planillas))

	serverURL := os.Getenv("SERVER_URL")
	if serverURL == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		serverURL = fmt.Sprintf("%s://%s", scheme, r.Host)
	}

	imageBase := serverURL

	tmpl := `<!DOCTYPE html>
<html lang="es">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="15">
<title>TrackPack - Centro de Control</title>
<style>
* { box-sizing: border-box; margin: 0; padding: 0; }
body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif; background: #0f0f1a; color: #e0e0e0; padding: 20px; }
h1 { font-size: 1.5rem; color: #fff; margin-bottom: 4px; }
h2 { font-size: 1.1rem; margin: 20px 0 10px; color: #fff; }
.subtitle { color: #888; font-size: 0.85rem; margin-bottom: 10px; }
.top-bar { display: flex; justify-content: space-between; align-items: center; margin-bottom: 10px; flex-wrap: wrap; gap: 8px; }
.refresh-btn { background: #1a1a2e; color: #42a5f5; border: 1px solid #2a2a40; padding: 6px 14px; border-radius: 6px; cursor: pointer; font-size: 0.8rem; }
.refresh-btn:hover { background: #22223a; }
.grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(170px, 1fr)); gap: 14px; margin-bottom: 24px; }
.card { background: #1a1a2e; border-radius: 12px; padding: 18px; border: 1px solid #2a2a40; }
.card .label { font-size: 0.7rem; text-transform: uppercase; color: #888; letter-spacing: 0.5px; }
.card .value { font-size: 1.8rem; font-weight: 700; margin-top: 4px; }
.card .value.green { color: #4caf50; }
.card .value.blue { color: #42a5f5; }
.card .value.orange { color: #ffa726; }
.card .value.red { color: #ef5350; }
.card .value.purple { color: #ab47bc; }
table { width: 100%; border-collapse: collapse; background: #1a1a2e; border-radius: 10px; overflow: hidden; border: 1px solid #2a2a40; margin-bottom: 10px; }
th { background: #16213e; color: #aaa; padding: 10px 14px; text-align: left; font-size: 0.75rem; text-transform: uppercase; letter-spacing: 0.5px; border-bottom: 1px solid #2a2a40; }
td { padding: 9px 14px; border-bottom: 1px solid #222; font-size: 0.85rem; vertical-align: middle; }
tr:last-child td { border-bottom: none; }
tr:hover td { background: #22223a; }
.badge { display: inline-block; background: #0d47a1; color: #90caf9; padding: 2px 8px; border-radius: 4px; font-size: 0.75rem; }
.badge.ok { background: #1b5e20; color: #a5d6a7; }
.badge.error { background: #b71c1c; color: #ef9a9a; }
.badge.danio { background: #b71c1c; color: #ef9a9a; }
.badge.gps { background: #1b5e20; color: #a5d6a7; }
.badge.foto { background: #4a148c; color: #ce93d8; cursor: pointer; }
.empty { text-align: center; padding: 30px; color: #555; font-style: italic; }
.footer { text-align: center; margin-top: 30px; font-size: 0.75rem; color: #555; padding-bottom: 40px; }
a { color: #42a5f5; text-decoration: none; }
a:hover { text-decoration: underline; }
.planilla-card { background: #1a1a2e; border-radius: 12px; border: 1px solid #2a2a40; margin-bottom: 12px; overflow: hidden; }
.planilla-header { padding: 14px 18px; background: #16213e; cursor: pointer; display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 8px; }
.planilla-header:hover { background: #1a2744; }
.planilla-body { padding: 0 18px 14px; display: none; }
.planilla-body.open { display: block; }
.planilla-body table { margin-top: 10px; }
.photo-grid { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 4px; }
.photo-grid a { display: block; }
.photo-grid img { width: 60px; height: 60px; object-fit: cover; border-radius: 4px; border: 1px solid #333; cursor: pointer; transition: transform 0.2s; }
.photo-grid img:hover { transform: scale(1.5); z-index: 10; position: relative; }
.lightbox { display: none; position: fixed; top: 0; left: 0; width: 100%; height: 100%; background: rgba(0,0,0,0.9); z-index: 999; justify-content: center; align-items: center; }
.lightbox img { max-width: 90%; max-height: 90%; border-radius: 8px; }
.lightbox.show { display: flex; }
.lightbox .close { position: absolute; top: 20px; right: 30px; color: #fff; font-size: 2rem; cursor: pointer; }
</style>
</head>
<body>
<div class="top-bar">
<div>
<h1>TrackPack — Centro de Control</h1>
<p class="subtitle" style="margin-bottom:0">Receptor de datos — v{{.Version}} — auto-refresh cada 15s</p>
</div>
<button class="refresh-btn" onclick="location.reload()">⟳ Recargar ahora</button>
</div>

<div class="grid">
<div class="card"><div class="label">Planillas Hoy</div><div class="value green">{{.PlanillasHoy}}</div></div>
<div class="card"><div class="label">Fotos Recibidas</div><div class="value blue">{{.TotalFotos}}</div></div>
<div class="card"><div class="label">Guias Distintas</div><div class="value orange">{{.TotalGuias}}</div></div>
<div class="card"><div class="label">Planillas Total</div><div class="value purple">{{.TotalPlanillas}}</div></div>
<div class="card"><div class="label">Lecturas Total</div><div class="value purple">{{.TotalLecturas}}</div></div>
<div class="card"><div class="label">Daño / Averia</div><div class="value red">{{.Danio}}</div></div>
<div class="card"><div class="label">Con GPS</div><div class="value purple">{{.ConGPS}}</div></div>
<div class="card"><div class="label">Funcionamiento</div><div class="value" style="font-size:1rem;color:#aaa">{{.Uptime}}</div></div>
</div>

<h2>📋 Planillas del dia ({{len .Planillas}})</h2>
{{range $i, $p := .Planillas}}
<div class="planilla-card">
<div class="planilla-header" onclick="toggle({{$i}})">
<div>
<strong style="color:#fff">#{{$p.Consecutivo}}</strong>
<span style="color:#aaa;margin-left:10px">{{$p.Vehiculo}}</span>
<span style="margin-left:10px">
{{if eq $p.Status "abierta"}}<span class="badge" style="background:#e65100;color:#ffcc80">Abierta</span>{{else}}<span class="badge ok">Cerrada</span>{{end}}
</span>
</div>
<div>
<span class="badge">{{$p.TotalGuias}} guias</span>
<span class="badge ok">{{$p.GuiasBuenas}} ok</span>
{{if gt $p.GuiasMalas 0}}<span class="badge error">{{$p.GuiasMalas}} problemas</span>{{end}}
<span class="badge foto">{{$p.FotosCount}} fotos</span>
<span style="color:#555;margin-left:8px;font-size:0.75rem">{{$p.CreatedAt}}</span>
</div>
</div>
<div class="planilla-body" id="body-{{$i}}">
<table>
<thead><tr><th>Codigo</th><th>Estado</th><th>Comentario</th><th>UUID</th><th>Device</th><th>Fotos</th><th>Checksum</th></tr></thead>
<tbody>
{{range $p.Lecturas}}
<tr>
<td><span class="badge">{{.Codigo}}</span></td>
<td>{{if eq .Estado "OK"}}<span class="badge ok">OK</span>{{else}}<span class="badge error">{{.Estado}}</span>{{end}}</td>
<td>{{if .Comentario}}<span style="color:#ffa726">{{.Comentario}}</span>{{else}}-{{end}}</td>
<td style="font-family:monospace;font-size:0.7rem;color:#888">{{if .UUID}}{{slice .UUID 0 8}}...{{else}}-{{end}}</td>
<td style="font-size:0.75rem">{{.DeviceID}}</td>
<td>
{{if .Fotos}}
<div class="photo-grid">
{{range .Fotos}}
<a href="{{$.ImageBase}}/{{.Path}}" target="_blank">
<img src="{{$.ImageBase}}/{{.Path}}" alt="foto {{.ID}}" onclick="event.preventDefault(); showLightbox(this.src)">
</a>
{{end}}
</div>
{{else}}-{{end}}
</td>
<td style="font-family:monospace;font-size:0.65rem;color:#666">{{if .Checksum}}{{slice .Checksum 0 12}}...{{else}}-{{end}}</td>
</tr>
{{end}}
</tbody>
</table>
</div>
</div>
{{else}}
<div class="empty">No hay planillas registradas hoy</div>
{{end}}

<h2>📸 Ultimas fotos recibidas</h2>
<table>
<thead><tr><th>Guia</th><th>Tipo</th><th>Escaner</th><th>Checksum</th><th>GPS</th><th>Foto</th><th>Fecha</th></tr></thead>
<tbody>
{{range .Ultimas}}<tr>
<td><span class="badge">{{.Guia}}</span></td>
<td>{{if eq .Tipo "PRINCIPAL"}}Principal{{else}}<span class="badge error">{{.Tipo}}</span>{{end}}</td>
<td>{{.ScannerID}}</td>
<td style="font-family:monospace;font-size:0.7rem;color:#888">{{if .Checksum}}{{slice .Checksum 0 16}}...{{else}}-{{end}}</td>
<td>{{if .Lat}}<span class="badge gps">{{printf "%.4f" .Lat}}, {{printf "%.4f" .Lng}}</span>{{else}}-{{end}}</td>
<td>
{{if .Path}}
<a href="{{$.ImageBase}}/{{.Path}}" target="_blank">
<img src="{{$.ImageBase}}/{{.Path}}" style="width:50px;height:50px;object-fit:cover;border-radius:4px;border:1px solid #333" alt="foto" onclick="event.preventDefault(); showLightbox(this.src)">
</a>
{{else}}-{{end}}
</td>
<td style="font-size:0.75rem">{{.CreatedAt}}</td>
</tr>{{else}}<tr><td colspan="7" class="empty">Aun no hay recepciones</td></tr>{{end}}
</tbody>
</table>

<div class="lightbox" id="lightbox" onclick="hideLightbox()">
<span class="close" onclick="hideLightbox()">&times;</span>
<img id="lightbox-img" src="">
</div>

<h2>⚙️ API</h2>
<pre style="background:#1a1a2e;color:#aaa;padding:14px;border-radius:10px;font-size:0.8rem;overflow-x:auto;border:1px solid #2a2a40;">
# Subir imagen
curl -X POST "{{.ServerURL}}/api/upload?guia=PAQ-001&escaner=DEV-01&tipo=PRINCIPAL&checksum=abc123" -F "imagen=@foto.webp"

# Enviar planilla
curl -X POST "{{.ServerURL}}/api/planillas" -H "Content-Type: application/json" -d '{"consecutivo":1,"vehiculo":"MOTORISTA | RUTERO | PLACA","device_id":"DEV-01"}'

# Enviar lectura
curl -X POST "{{.ServerURL}}/api/lecturas" -H "Content-Type: application/json" -d '{"plantilla_id":1,"codigo":"FD123456","uuid":"abc-123","device_id":"DEV-01","checksum":"def456"}'

# Dashboard JSON
curl {{.ServerURL}}/api/dashboard

# Planillas del dia
curl {{.ServerURL}}/api/planillas/dia

# Detalle de planilla con lecturas y fotos
curl {{.ServerURL}}/api/planillas/1/lecturas</pre>

<div class="footer">
TrackPack v{{.Version}} — <span id="clock"></span>
</div>

<script>
function toggle(i) {
  var el = document.getElementById('body-' + i);
  el.classList.toggle('open');
}
function showLightbox(src) {
  document.getElementById('lightbox').classList.add('show');
  document.getElementById('lightbox-img').src = src;
}
function hideLightbox() {
  document.getElementById('lightbox').classList.remove('show');
}
document.addEventListener('keydown', function(e) {
  if (e.key === 'Escape') hideLightbox();
});
function updateClock() {
  var now = new Date();
  document.getElementById('clock').textContent = now.toLocaleString();
}
updateClock();
setInterval(updateClock, 1000);
</script>
</body>
</html>`

	hoy := len(planillas)
	if planillas == nil {
		planillas = []PlanillaConLecturas{}
	}

	ultimas := d.Ultimas
	if ultimas == nil {
		ultimas = []FotoRow{}
	}

	tpl, err := template.New("dashboard").Funcs(template.FuncMap{
		"slice": func(s string, start, end int) string {
			if start > len(s) {
				return ""
			}
			if end > len(s) {
				end = len(s)
			}
			return s[start:end]
		},
	}).Parse(tmpl)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	data := struct {
		Version       string
		ServerURL     string
		ImageBase     string
		Uptime        string
		TotalGuias    int
		TotalFotos    int
		TotalPlanillas int
		TotalLecturas int
		PlanillasHoy  int
		Principales   int
		Danio         int
		ConGPS        int
		Planillas     []PlanillaConLecturas
		Ultimas       []FotoRow
	}{
		Version:        version,
		ServerURL:      serverURL,
		ImageBase:      imageBase,
		Uptime:         d.Uptime,
		TotalGuias:     d.TotalGuias,
		TotalFotos:     d.TotalFotos,
		TotalPlanillas: d.TotalPlanillas,
		TotalLecturas:  d.TotalLecturas,
		PlanillasHoy:   hoy,
		Principales:    d.Principales,
		Danio:          d.Danio,
		ConGPS:         d.ConGPS,
		Planillas:      planillas,
		Ultimas:        ultimas,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	tpl.Execute(w, data)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func extFromContentType(ct string) string {
	switch {
	case strings.Contains(ct, "jpeg"), strings.Contains(ct, "jpg"):
		return ".jpg"
	case strings.Contains(ct, "png"):
		return ".png"
	case strings.Contains(ct, "bmp"):
		return ".bmp"
	case strings.Contains(ct, "tiff"), strings.Contains(ct, "tif"):
		return ".tiff"
	case strings.Contains(ct, "webp"):
		return ".webp"
	default:
		return ".jpg"
	}
}

