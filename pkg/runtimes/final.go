package runtimes

// A runtime whose process can live on after it has stopped serving for good, answering its health path with a
// failure no wait cures. An instance out of traffic whose runtime says so is stopped and launched again, since a
// process that only fails its health is otherwise waited on for as long as it lives
type HealthFinal interface {
	// Why a health answer says the process will never serve again, false for one a wait may cure
	FinalHealth(status int, body string) (why string, final bool)
}
