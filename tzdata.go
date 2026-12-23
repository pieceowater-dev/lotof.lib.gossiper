package gossiper

// Every service imports this package, and their images may come without a
// time zone database: without one time.LoadLocation("Asia/Almaty") fails.
// The embedded copy is used only when the system has none.
import _ "time/tzdata"
