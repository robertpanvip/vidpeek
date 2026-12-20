package main

import (
    "fmt"
    "os"
    "time"
    "github.com/robertpanvip/vidpeek/sniffer"
)

func main() {
    url := os.Args[1]
    r, err := sniffer.FetchWithTrace(url, sniffer.Options{Timeout: 20*time.Second, Browser: false})
    if err != nil { fmt.Println("ERR:", err); return }
    fmt.Println("resolver:", r.Resolver, "finalURL:", r.FinalURL)
    fmt.Println("entries:")
    for _, e := range r.Entries {
        fmt.Printf("  [%s] %s  label=%s\n", e.Format, e.URL, e.Label)
    }
    eps := sniffer.ExtractEpisodes(string(r.Body), r.FinalURL)
    fmt.Printf("episodes: %d\n", len(eps))
    for i, e := range eps {
        if i >= 3 { break }
        fmt.Printf("  ep%d: %s -> %s\n", i+1, e.Title, e.URL)
    }
}
