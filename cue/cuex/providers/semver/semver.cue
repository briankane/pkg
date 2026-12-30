package semver

// #Highest returns the highest of versions within range. Versions that are not
// semver are skipped; none left is an error.
#Highest: {
	#do:       "highest"
	#provider: "semver"
	$params: {
		// +usage=The versions to choose from, such as a registry's tags
		versions: [...string]
		// +usage=A semver range, such as ^1.2 or >=1.0 <2.0; unset takes any release, not a prerelease
		range?: string
	}
	$returns?: {
		// +usage=The version chosen, as written in versions
		version: string
	}
}

// #Satisfies says whether version is within range.
#Satisfies: {
	#do:       "satisfies"
	#provider: "semver"
	$params: {
		version: string
		range:   string
	}
	$returns?: {
		ok: bool
	}
}
