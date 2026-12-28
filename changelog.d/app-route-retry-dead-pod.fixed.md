A request the cell router balances to an app pod that has just died (evicted, OOM killed, its node lost) now goes to another pod of the app instead of failing with 502 or waiting 30 seconds (#1838)
