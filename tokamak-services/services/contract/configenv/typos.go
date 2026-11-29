package configenv

func oneEditApart(first, second string) bool {
	if len(first) == len(second) {
		var positions []int
		for index := range first {
			if first[index] != second[index] {
				positions = append(positions, index)
				if len(positions) > 2 {
					return false
				}
			}
		}
		if len(positions) == 1 {
			return true
		}
		return len(positions) == 2 && positions[1] == positions[0]+1 &&
			first[positions[0]] == second[positions[1]] && first[positions[1]] == second[positions[0]]
	}
	if len(first) > len(second) {
		first, second = second, first
	}
	if len(second)-len(first) != 1 {
		return false
	}
	for index := range first {
		if first[index] != second[index] {
			return first[index:] == second[index+1:]
		}
	}
	return true
}
