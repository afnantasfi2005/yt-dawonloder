package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed static/*
var staticFiles embed.FS

type DownloadJob struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Format    string    `json:"format"`
	Quality   string    `json:"quality"`
	Status    string    `json:"status"`
	Filename  string    `json:"filename"`
	Progress  float64   `json:"progress"`
	CreatedAt time.Time `json:"created_at"`
}

var (
	jobs          = sync.Map{}
	cleanupTicker = time.NewTicker(30 * time.Minute)
)

func init() {
	go cleanupOldJobs()
}

func main() {
	ytPath := os.Getenv("YTDLP_PATH")
	if ytPath == "" {
		ytPath = filepath.Join(".", "bin", "yt-dlp")
	}
	if _, err := os.Stat(ytPath); os.IsNotExist(err) {
		log.Fatal("❌ yt-dlp not found at:", ytPath)
	}
	os.Setenv("YTDLP_PATH", ytPath)
	log.Println("✅ yt-dlp located at:", ytPath)

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		log.Fatal("❌ ffmpeg not found in PATH – install it!")
	}
	log.Println("✅ ffmpeg found")

	mux := http.NewServeMux()
	mux.HandleFunc("/", serveFrontend)
	mux.HandleFunc("/api/download", handleDownload)
	mux.HandleFunc("/api/status/", handleStatus)
	mux.HandleFunc("/api/files/", handleFileDownload)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8443"
	}
	addr := ":" + port

	server := &http.Server{
		Addr:         addr,
		Handler:      corsMiddleware(mux),
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 15 * time.Minute,
	}

	log.Printf("🔥 ShadowCat listening on http://localhost:%s", port)

	if os.Getenv("RENDER") != "" {
		log.Fatal(server.ListenAndServe())
	} else {
		if _, err := os.Stat("cert.pem"); err == nil {
			log.Fatal(server.ListenAndServeTLS("cert.pem", "key.pem"))
		} else {
			log.Println("⚠️ No cert.pem found – running HTTP only")
			log.Fatal(server.ListenAndServe())
		}
	}
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func serveFrontend(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		data, _ := staticFiles.ReadFile("static/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(data)
		return
	}
	data, err := staticFiles.ReadFile(strings.TrimPrefix(r.URL.Path, "/"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Write(data)
}

func handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "METHOD NOT ALLOWED", 405)
		return
	}
	var req struct {
		URL     string `json:"url"`
		Format  string `json:"format"`
		Quality string `json:"quality"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if req.URL == "" {
		http.Error(w, "URL required", 400)
		return
	}
	if req.Quality == "" {
		req.Quality = "720"
	}

	jobID := fmt.Sprintf("%d", time.Now().UnixNano())
	job := &DownloadJob{
		ID:        jobID,
		URL:       req.URL,
		Format:    req.Format,
		Quality:   req.Quality,
		Status:    "queued",
		CreatedAt: time.Now(),
	}
	jobs.Store(jobID, job)
	go processJob(job)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"id": jobID})
}

func processJob(job *DownloadJob) {
	job.Status = "processing"
	jobs.Store(job.ID, job)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	ytdlp := os.Getenv("YTDLP_PATH")

	var formatArg string
	if job.Quality == "best" {
		formatArg = "bestvideo+bestaudio/best"
	} else {
		formatArg = fmt.Sprintf("bestvideo[height<=%s]+bestaudio/best[height<=%s]", job.Quality, job.Quality)
	}

	outTemplate := filepath.Join(os.TempDir(), fmt.Sprintf("%s_%%(title)s.%%(ext)s", job.ID))

	cmd := exec.CommandContext(ctx, ytdlp,
		"--no-playlist",
		"--format", formatArg,
		"--merge-output-format", "mp4",
		"--output", outTemplate,
		"--no-progress",
		"--newline",
		job.URL,
	)

	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	cmd.Start()

	go func() {
		buf := make([]byte, 512)
		for {
			n, err := stdout.Read(buf)
			if err != nil {
				break
			}
			line := string(buf[:n])
			if strings.Contains(line, "%") {
				var p float64
				fmt.Sscanf(line, "[download] %f%%", &p)
				if p > 0 {
					job.Progress = p
					jobs.Store(job.ID, job)
				}
			}
		}
	}()

	errOutput := make([]byte, 0)
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := stderr.Read(buf)
			if err != nil {
				break
			}
			errOutput = append(errOutput, buf[:n]...)
		}
	}()

	err := cmd.Wait()
	if err != nil {
		job.Status = "error"
		job.Filename = string(errOutput)
		if job.Filename == "" {
			job.Filename = err.Error()
		}
		jobs.Store(job.ID, job)
		return
	}

	files, _ := filepath.Glob(filepath.Join(os.TempDir(), job.ID+"_*"))
	if len(files) > 0 {
		job.Filename = filepath.Base(files[0])
		job.Status = "done"
		job.Progress = 100.0
		jobs.Store(job.ID, job)
		time.AfterFunc(2*time.Hour, func() {
			os.Remove(files[0])
			jobs.Delete(job.ID)
		})
	} else {
		job.Status = "error"
		job.Filename = "File not found after download"
		jobs.Store(job.ID, job)
	}
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/status/")
	if id == "" {
		http.Error(w, "missing ID", 400)
		return
	}
	val, ok := jobs.Load(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	job := val.(*DownloadJob)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(job)
}

func handleFileDownload(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/files/")
	if id == "" {
		http.Error(w, "missing ID", 400)
		return
	}
	val, ok := jobs.Load(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	job := val.(*DownloadJob)
	if job.Status != "done" {
		http.Error(w, "not ready", 409)
		return
	}
	filePath := filepath.Join(os.TempDir(), job.Filename)
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		http.Error(w, "file expired or missing", 404)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", job.Filename))
	w.Header().Set("Content-Type", "video/mp4")
	http.ServeFile(w, r, filePath)
}

func cleanupOldJobs() {
	for range cleanupTicker.C {
		now := time.Now()
		jobs.Range(func(key, value any) bool {
			job := value.(*DownloadJob)
			if now.Sub(job.CreatedAt) > 3*time.Hour {
				if job.Filename != "" {
					os.Remove(filepath.Join(os.TempDir(), job.Filename))
				}
				jobs.Delete(key)
			}
			return true
		})
	}
}
