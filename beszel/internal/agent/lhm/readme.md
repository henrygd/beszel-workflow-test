graph TD
A["getTempsWindows() called"] --> B{"Process initialized?"}
B -->|No| C["Initialize process once"]
B -->|Yes| D{"Process running?"}
C --> E["Extract embedded exe to temp dir"]
E --> F["Start beszel_lhm.exe"]
F --> G["Process runs forever in background"]
G --> D
D -->|Yes| H["Send 'getTemps' command"]
D -->|No| I["Return error: process not running"]
H --> J["Read temperature data"]
J --> K["Return fresh temperatures"]

    L["CleanupTemperatureProcess()"] --> M["Kill process"]
    M --> N["Close pipes"]
    N --> O["Remove temp directory"]
