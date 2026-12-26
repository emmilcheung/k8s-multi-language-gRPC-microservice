import { installHistoryGuard } from "@/lib/history-guard";

// Next runs this file before hydration, which is before the router listens.
installHistoryGuard();
