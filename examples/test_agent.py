from agent import ask


def test_changes_the_booking():
    assert "6 people" in ask("I'm Mrs Okafor, booking CL-1002. Can you make it 6 people?")
