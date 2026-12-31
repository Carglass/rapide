Feature: Vacuity check

  Scenario: A Then step that evaluates no expectation fails
    Given a number 42
    Then the number is silently accepted
