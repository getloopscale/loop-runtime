CI: the pull request tier now selects the tests that read a file outside their package through `filepath.Join("..", ...)`, as it already did for `"../"` paths. (#2019)
