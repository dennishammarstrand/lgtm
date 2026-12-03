package main

// terminalCellSize is unknown on Windows; pictures assume 1:2 cells.
func terminalCellSize() cellSize { return cellSize{} }
