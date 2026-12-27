Feature: Select a language without changing a challenge

  Scenario: English overrides a German browser across visits
    Given a German browser opens a solved challenge
    When I follow the English language link
    Then the same challenge and its saved results appear in English
    And the catalogue remembers English on my next visit
    And no cluster action or progress change occurred
